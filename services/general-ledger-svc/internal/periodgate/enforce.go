package periodgate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/close"
	"zoiko.io/general-ledger-svc/internal/domain"
)

// REF-05 phase 4: PERIOD_GATE_MODE=enforce.
//
// Every dated period check asks accounting-period-svc (the period authority) and the legacy
// financial-close-svc check at the same time, and returns the STRICTER answer:
//
//   - accounting-period-svc decides whether the date may be posted to at all. A date it has no
//     period for, an ambiguous date, or no answer is refused; it never defaults to open.
//   - the legacy check keeps ACC-14's finer posting policy, which REF-05's single SOFT_CLOSED state
//     cannot express: SOFT_CLOSE admits an authorized override, CLOSE_REVIEW only designated close
//     journals. Taking the stricter answer keeps both rules.
//
// The returned errors are the ones GL's handlers already act on (override, close journal, 412),
// plus the REF-05 refusals in domain (not registered, ambiguous, authority unavailable).

// DefaultEnforceTimeout bounds the accounting-period-svc call when it is binding.
const DefaultEnforceTimeout = 2 * time.Second

// Enforcer is the phase-4 close.Client. Safe for concurrent use. Its decisions are counted in
// gl_period_gate_enforced_total{outcome=allowed|conditional|refused, by=gate|legacy|both|none}.
type Enforcer struct {
	inner     close.Client
	gate      Resolver
	m         *Metrics
	decisions *prometheus.CounterVec
	log       *zap.Logger
	timeout   time.Duration
}

func NewEnforcer(inner close.Client, gate Resolver, m *Metrics, reg prometheus.Registerer, log *zap.Logger, timeout time.Duration) *Enforcer {
	if timeout <= 0 {
		timeout = DefaultEnforceTimeout
	}
	d := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name:        "gl_period_gate_enforced_total",
		Help:        "Period checks decided by the enforced REF-05 gate, by outcome and by which answer decided it.",
		ConstLabels: prometheus.Labels{"service": "general-ledger-svc"},
	}, []string{"outcome", "by"})
	if reg != nil {
		reg.MustRegister(d)
	}
	return &Enforcer{inner: inner, gate: gate, m: m, decisions: d, log: log, timeout: timeout}
}

// CheckPeriodOpen has no posting date, so accounting-period-svc cannot be asked: refused. Every
// posting path passes the date through CheckPeriodOpenAt.
func (e *Enforcer) CheckPeriodOpen(_ context.Context, _, legalEntityID, periodName string) error {
	e.log.Error("undated period check refused under PERIOD_GATE_MODE=enforce",
		zap.String("legal_entity_id", legalEntityID), zap.String("fiscal_period", periodName))
	e.decisions.WithLabelValues("refused", "none").Inc()
	return domain.ErrPostingDateRequired
}

func (e *Enforcer) CheckPeriodOpenAt(ctx context.Context, tenantID string, ref close.PeriodRef) error {
	if ref.PostingDate.IsZero() {
		return e.CheckPeriodOpen(ctx, tenantID, ref.LegalEntityID, ref.PeriodName)
	}
	gctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	gateCh := make(chan Resolution, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				gateCh <- Resolution{Outcome: GateError, Code: "PANIC"}
			}
		}()
		gateCh <- e.gate.Resolve(gctx, tenantID, ref.LegalEntityID, ref.PostingDate.String())
	}()
	legacyErr := e.inner.CheckPeriodOpenAt(ctx, tenantID, ref)
	res := <-gateCh

	gateErr := GateDecision(res)
	err := Stricter(legacyErr, gateErr)

	legacy := ClassifyLegacy(legacyErr)
	agree := Compare(legacy, res.Outcome)
	e.m.Comparisons.WithLabelValues(string(legacy), string(res.Outcome), agree).Inc()
	e.decisions.WithLabelValues(outcomeOf(err), decidedBy(err, legacyErr, gateErr)).Inc()
	if err != nil && !errors.Is(err, domain.ErrSoftCloseOverrideRequired) && !errors.Is(err, domain.ErrCloseJournalsOnly) {
		// No amounts, descriptions or other journal content.
		e.log.Info("period gate refused posting",
			zap.String("journal_id", ref.JournalID),
			zap.String("legal_entity_id", ref.LegalEntityID),
			zap.String("posting_date", ref.PostingDate.String()),
			zap.String("legacy", string(legacy)),
			zap.String("gate", string(res.Outcome)),
			zap.String("gate_state", res.State),
			zap.String("gate_reason", res.Reason),
			zap.String("gate_code", res.Code),
			zap.Error(err))
	}
	return err
}

// GateDecision maps an accounting-period-svc resolution to the GL period error it stands for.
func GateDecision(r Resolution) error {
	switch r.Outcome {
	case GateAllowed:
		return nil
	case GateBlocked:
		// SOFT_CLOSED is "allowed only with the soft-close exception": GL's authorized soft-close override.
		if r.State == "SOFT_CLOSED" {
			return domain.ErrSoftCloseOverrideRequired
		}
		return fmt.Errorf("%w (accounting-period-svc: %s, %s)", domain.ErrPeriodHardClosed, orUnknown(r.State), orUnknown(r.Reason))
	case GateNotFound:
		return domain.ErrPeriodNotRegistered
	case GateAmbiguous:
		return domain.ErrPeriodAmbiguous
	default:
		return fmt.Errorf("%w (%s)", domain.ErrPeriodAuthorityUnavailable, orUnknown(r.Code))
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// severity orders period errors from "post" to "never post". A definitive refusal outranks "could
// not confirm", so a caller is not told to retry a posting that a closed period will always refuse.
func severity(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, domain.ErrSoftCloseOverrideRequired):
		return 1
	case errors.Is(err, domain.ErrCloseJournalsOnly):
		return 2
	case errors.Is(err, domain.ErrPeriodHardClosed), errors.Is(err, domain.ErrPeriodLocked):
		return 5
	case errors.Is(err, domain.ErrPeriodNotRegistered), errors.Is(err, domain.ErrPeriodAmbiguous):
		return 4
	default: // unavailable, either side, or anything unrecognized
		return 3
	}
}

// Stricter returns whichever answer refuses more; on a tie the legacy answer (it carries ACC-14's own wording).
func Stricter(legacy, gate error) error {
	if severity(gate) > severity(legacy) {
		return gate
	}
	return legacy
}

func outcomeOf(err error) string {
	switch severity(err) {
	case 0:
		return "allowed"
	case 1, 2:
		return "conditional"
	default:
		return "refused"
	}
}

func decidedBy(final, legacy, gate error) string {
	ls, gs, fs := severity(legacy), severity(gate), severity(final)
	switch {
	case fs == 0:
		return "none"
	case ls == fs && gs == fs:
		return "both"
	case gs == fs:
		return "gate"
	default:
		return "legacy"
	}
}
