// Package feed turns register events (permits, IP, officers, matters) into LEG-12 obligation handling.
//
// A register event is not a deadline. It becomes one only when (a) a rule the content owners configured names the
// event type, and (b) jurisdiction-rules-svc, from a verified released pack, calculates the due date. Anything less
// leaves a visible outcome row and never a due date: "missing or ambiguous rule or trigger blocks certified due date".
//
// The clock itself is started by the existing POST /v1/obligations/evaluate path (every rule of obligation creation
// and clock creation applies), reached in-process by the Evaluator. This package decides only whether to ask.
package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
)

// Store is the persistence the intake needs.
type Store interface {
	FeedRulesForEvent(ctx context.Context, tenantID, sourceService, eventType string) ([]*domain.FeedRule, error)
	GetFeedRule(ctx context.Context, tenantID, ruleID string) (*domain.FeedRule, error)
	InsertFeedIntake(ctx context.Context, in domain.FeedIntake, actor string) (*domain.FeedIntake, bool, error)
	UpdateFeedIntake(ctx context.Context, tenantID, intakeID string, in domain.FeedIntake, actor string) (*domain.FeedIntake, error)
	GetFeedIntake(ctx context.Context, tenantID, intakeID string) (*domain.FeedIntake, error)
	ListFeedIntake(ctx context.Context, tenantID string, f domain.FeedIntakeFilter) ([]*domain.FeedIntake, error)
}

// Evaluation is one request to raise an obligation and start its clock.
type Evaluation struct {
	TenantID         string
	LegalEntityID    string
	IdempotencyKey   string
	CorrelationID    string
	Rule             *domain.FeedRule
	JurisdictionCode string
	Facts            domain.DueFacts
	EventID          string
	EventType        string
	EventTime        time.Time
	SourceObjectType string
	SourceObjectID   string
}

// EvalResult is the answer of the evaluate path, reduced to what the intake classifies.
type EvalResult struct {
	Status       int
	Error        string
	Detail       string
	Outcome      string // the jurisdiction calculation outcome when it refused
	DecisionID   string
	ObligationID string
	ClockID      string
}

// Evaluator raises the obligation and starts the clock through POST /v1/obligations/evaluate.
type Evaluator interface {
	Evaluate(ctx context.Context, e Evaluation) (EvalResult, error)
}

// Intake consumes register events and re-evaluates gaps.
type Intake struct {
	store     Store
	eval      Evaluator
	principal string
	log       *zap.Logger
	now       func() time.Time
}

// New builds the intake; principal is the service principal the evaluations run as (it needs OBLIGATION_CREATE and
// OBLIGATION_CLOCK_CREATE on each entity, and OBLIGATION_CALCULATION_CALCULATE on jurisdiction-rules-svc).
func New(st Store, ev Evaluator, principal string, log *zap.Logger) *Intake {
	return &Intake{store: st, eval: ev, principal: principal, log: log, now: func() time.Time { return time.Now().UTC() }}
}

// WithClock overrides now (tests).
func (in *Intake) WithClock(now func() time.Time) *Intake { in.now = now; return in }

// ── parsing ──────────────────────────────────────────────────────────────────

type event struct {
	raw           []byte
	root          map[string]any
	eventID       string
	eventType     string
	tenantID      string
	legalEntityID string
	jurisdiction  string
	sourceService string
	correlation   string
	occurredAt    time.Time
	objectType    string
	objectID      string
}

// objectKeys names, per event family, the top-level or payload field holding the id of the register object.
var objectKeys = []struct {
	prefix, objectType string
	keys               []string
}{
	{"permit.", "permit", []string{"permit_id"}},
	{"ip.", "ip_asset", []string{"asset_id"}},
	{"matter.", "legal_matter", []string{"matter_id"}},
	{"office_appointment.", "office_appointment", []string{"action_id", "payload.appointment_id", "payload.appointment.appointment_id"}},
}

func parseEvent(raw []byte) (*event, bool) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return nil, false
	}
	e := &event{raw: raw, root: root}
	e.eventID, e.eventType = str(root, "event_id"), str(root, "event_type")
	e.tenantID, e.legalEntityID = str(root, "tenant_id"), str(root, "legal_entity_id")
	e.jurisdiction, e.sourceService, e.correlation = str(root, "jurisdiction"), str(root, "source_service"), str(root, "correlation_id")
	if t, err := time.Parse(time.RFC3339Nano, str(root, "occurred_at")); err == nil {
		e.occurredAt = t.UTC()
	}
	for _, f := range objectKeys {
		if strings.HasPrefix(e.eventType, f.prefix) {
			e.objectType = f.objectType
			for _, k := range f.keys {
				if v := lookup(root, k); v != "" {
					e.objectID = v
					break
				}
			}
		}
	}
	if e.objectType == "" {
		if i := strings.Index(e.eventType, "."); i > 0 {
			e.objectType = e.eventType[:i]
		}
	}
	return e, e.eventID != "" && e.eventType != "" && e.tenantID != "" && e.objectID != ""
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return strings.TrimSpace(s)
}

// lookup reads a dotted path out of the event JSON and returns it as a string ("" when absent or not a scalar).
func lookup(root map[string]any, path string) string {
	var cur any = root
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[part]
	}
	switch v := cur.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return fmt.Sprintf("%v", v)
	}
	return ""
}

// defaultJurisdictionPaths are where the register events carry a jurisdiction besides the envelope field.
var defaultJurisdictionPaths = []string{"payload.permit.jurisdiction_id", "payload.asset.jurisdiction", "payload.jurisdiction"}

func (e *event) jurisdictionFor(rule *domain.FeedRule) string {
	if rule != nil && rule.JurisdictionPath != "" {
		return lookup(e.root, rule.JurisdictionPath)
	}
	if e.jurisdiction != "" {
		return e.jurisdiction
	}
	for _, p := range defaultJurisdictionPaths {
		if v := lookup(e.root, p); v != "" {
			return v
		}
	}
	return ""
}

// basis is the event's own basis: set by the register's date sweeps (DATE_ONLY, SCHEDULED_TERM_END), absent on an
// event an authority or officer evidence produced.
func (e *event) basis() string {
	if v := lookup(e.root, "payload.basis"); v != "" {
		return v
	}
	return lookup(e.root, "payload.detail.basis")
}

func parseAnchor(v string) (string, bool) {
	if v == "" {
		return "", false
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t.Format("2006-01-02"), true
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t.UTC().Format("2006-01-02"), true
	}
	return "", false
}

func factsFor(kind, date string) domain.DueFacts {
	switch kind {
	case domain.FeedAnchorRegistrationDate:
		return domain.DueFacts{RegistrationDate: date}
	case domain.FeedAnchorAnniversaryDate:
		return domain.DueFacts{AnniversaryDate: date}
	case domain.FeedAnchorPeriodEnd:
		return domain.DueFacts{PeriodEnd: date}
	}
	return domain.DueFacts{EventDate: date}
}

// ── evaluation ───────────────────────────────────────────────────────────────

// Result counts what one event did.
type Result struct {
	Ignored  bool
	Recorded int
	Started  int
	Matched  int
}

// Handle applies one raw event. An error means the event must be retried (the jurisdiction service, authorization or
// the store could not answer); outcomes that are gaps are recorded and are not errors.
func (in *Intake) Handle(ctx context.Context, raw []byte) (Result, error) {
	ev, ok := parseEvent(raw)
	if !ok || ev.sourceService == "obligations-svc" {
		return Result{Ignored: true}, nil
	}
	rules, err := in.store.FeedRulesForEvent(ctx, ev.tenantID, ev.sourceService, ev.eventType)
	if err != nil {
		return Result{}, err
	}
	if len(rules) == 0 {
		if !domain.WatchedEvents[ev.eventType] {
			return Result{Ignored: true}, nil
		}
		row := in.base(ev, nil)
		row.Outcome = domain.FeedNoMapping
		row.Detail = map[string]any{"why": "no obligation rule is configured for this register event; it is not a deadline until the content owners map it"}
		_, created, err := in.store.InsertFeedIntake(ctx, row, in.principal)
		if created {
			return Result{Recorded: 1}, err
		}
		return Result{}, err
	}
	res, err := in.applyRules(ctx, ev, rules, in.principal)
	if err == nil && res.Matched == 0 && domain.WatchedEvents[ev.eventType] {
		row := in.base(ev, nil)
		row.Outcome = domain.FeedNoMapping
		row.JurisdictionCode = ev.jurisdictionFor(nil)
		row.Detail = map[string]any{"why": "rules exist for this event type but none for the jurisdiction the event names"}
		if _, created, ierr := in.store.InsertFeedIntake(ctx, row, in.principal); ierr != nil {
			return res, ierr
		} else if created {
			res.Recorded++
			res.Ignored = false
		}
	}
	return res, err
}

func (in *Intake) applyRules(ctx context.Context, ev *event, rules []*domain.FeedRule, actor string) (Result, error) {
	res := Result{}
	for _, rule := range rules {
		row, matched, err := in.evaluateRule(ctx, ev, rule)
		if err != nil {
			return res, err
		}
		if !matched {
			continue
		}
		res.Matched++
		stored, created, err := in.store.InsertFeedIntake(ctx, row, actor)
		if err != nil {
			return res, err
		}
		if created {
			res.Recorded++
			if stored.Outcome == domain.FeedClockStarted {
				res.Started++
			}
		}
	}
	if res.Recorded == 0 && res.Started == 0 {
		res.Ignored = true
	}
	return res, nil
}

func (in *Intake) base(ev *event, rule *domain.FeedRule) domain.FeedIntake {
	t := ev.occurredAt
	if t.IsZero() || t.After(in.now()) {
		t = in.now()
	}
	row := domain.FeedIntake{TenantID: ev.tenantID, SourceEventID: ev.eventID, SourceService: ev.sourceService, EventType: ev.eventType,
		SourceObjectType: ev.objectType, SourceObjectID: ev.objectID, LegalEntityID: ev.legalEntityID, EventBasis: ev.basis(),
		Event: json.RawMessage(ev.raw), EventTime: t, Detail: map[string]any{}}
	if rule != nil {
		row.RuleID = rule.RuleID
	}
	return row
}

// evaluateRule decides one (event, rule). matched is false when the rule names another jurisdiction.
func (in *Intake) evaluateRule(ctx context.Context, ev *event, rule *domain.FeedRule) (domain.FeedIntake, bool, error) {
	row := in.base(ev, rule)
	juris := ev.jurisdictionFor(rule)
	row.JurisdictionCode = juris
	if rule.JurisdictionCode != domain.AnyJurisdiction && juris != "" && !strings.EqualFold(rule.JurisdictionCode, juris) {
		return row, false, nil
	}
	if domain.NonAuthoritativeBases[row.EventBasis] {
		row.Outcome = domain.FeedBasisNotAuthority
		row.Detail = map[string]any{"basis": row.EventBasis, "why": "this date was calculated by the register from an expiry date, not found by the issuing authority or office; authority evidence outranks it, so no certified due date is started from it"}
		return row, true, nil
	}
	if juris == "" || (rule.JurisdictionCode != domain.AnyJurisdiction && !strings.EqualFold(rule.JurisdictionCode, juris)) {
		row.Outcome = domain.FeedNoJurisdiction
		row.Detail = map[string]any{"why": "the event names no jurisdiction, so no jurisdiction rule can be asked", "looked_in": jurisdictionPlaces(rule)}
		return row, true, nil
	}
	date, ok := parseAnchor(lookup(ev.root, rule.AnchorPath))
	if !ok {
		row.Outcome = domain.FeedNoAnchor
		row.Detail = map[string]any{"why": "the event carries no usable date at the rule's anchor_path", "anchor_path": rule.AnchorPath}
		return row, true, nil
	}
	row.AnchorDate = date
	res, err := in.eval.Evaluate(ctx, Evaluation{TenantID: ev.tenantID, LegalEntityID: ev.legalEntityID,
		IdempotencyKey: "rf-" + ev.eventID + "-" + rule.RuleID, CorrelationID: correlationOf(ev), Rule: rule, JurisdictionCode: juris,
		Facts: factsFor(rule.AnchorKind, date), EventID: ev.eventID, EventType: ev.eventType, EventTime: row.EventTime,
		SourceObjectType: ev.objectType, SourceObjectID: ev.objectID})
	if err != nil {
		return row, true, err
	}
	switch {
	case res.Status == 200 || res.Status == 201:
		row.Outcome, row.ObligationID, row.ClockID, row.CalculationOutcome = domain.FeedClockStarted, res.ObligationID, res.ClockID, domain.CalculationOutcomeCalculated
		row.DecisionID = res.DecisionID
		row.Detail = map[string]any{"why": "jurisdiction-rules-svc calculated the due date from a verified released pack"}
	case res.Status == 422 && res.Error == "calculation_refused":
		row.CalculationOutcome, row.DecisionID = res.Outcome, res.DecisionID
		row.Detail = map[string]any{"why": res.Detail, "jurisdiction_outcome": res.Outcome}
		row.Outcome = domain.FeedCalculationRefused
		if res.Outcome == "NO_OBLIGATION_RULE" {
			row.Outcome = domain.FeedNoRule
			row.Detail["why"] = "jurisdiction-rules-svc holds no obligation rule for " + rule.RuleObligationCode + " in " + juris + "; no due date is certified"
		}
	case res.Status == 503 && res.Error == "rule_pack_not_certified":
		row.Outcome = domain.FeedRuleNotCertified
		row.Detail = map[string]any{"why": res.Detail}
	case res.Status >= 500:
		return row, true, fmt.Errorf("register feed: evaluate answered %d %s for event %s", res.Status, res.Error, ev.eventID)
	default:
		row.Outcome = domain.FeedEvaluationRefused
		row.Detail = map[string]any{"http_status": res.Status, "error": res.Error, "why": res.Detail}
	}
	return row, true, nil
}

func jurisdictionPlaces(rule *domain.FeedRule) []string {
	if rule != nil && rule.JurisdictionPath != "" {
		return []string{rule.JurisdictionPath}
	}
	return append([]string{"jurisdiction"}, defaultJurisdictionPaths...)
}

func correlationOf(ev *event) string {
	if ev.correlation != "" {
		return ev.correlation
	}
	return "register-feed-" + ev.eventID
}

// ── re-evaluation ────────────────────────────────────────────────────────────

// ReevaluateResult counts what a re-evaluation did.
type ReevaluateResult struct {
	Examined   int `json:"examined"`
	Started    int `json:"clocks_started"`
	StillGap   int `json:"still_gap"`
	Superseded int `json:"superseded"`
	Skipped    int `json:"skipped"`
	Failed     int `json:"failed"`
}

// Reevaluate evaluates the stored events of the re-evaluable gaps again, for example after content was published or
// a rule was configured. It starts a clock only when jurisdiction-rules-svc now certifies a due date.
func (in *Intake) Reevaluate(ctx context.Context, tenantID, legalEntityID, actor string, limit int) (ReevaluateResult, error) {
	out := ReevaluateResult{}
	rows, err := in.store.ListFeedIntake(ctx, tenantID, domain.FeedIntakeFilter{LegalEntityID: legalEntityID, GapsOnly: true, Limit: limit})
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		if !domain.FeedReevaluable(r.Outcome) {
			continue
		}
		out.Examined++
		full, err := in.store.GetFeedIntake(ctx, tenantID, r.IntakeID)
		if err != nil {
			out.Failed++
			continue
		}
		if err := in.reevaluateOne(ctx, full, actor, &out); err != nil {
			out.Failed++
			in.log.Warn("register feed: re-evaluation failed", zap.String("intake_id", r.IntakeID), zap.Error(err))
		}
	}
	return out, nil
}

func (in *Intake) reevaluateOne(ctx context.Context, row *domain.FeedIntake, actor string, out *ReevaluateResult) error {
	ev, ok := parseEvent(row.Event)
	if !ok {
		out.Skipped++
		return nil
	}
	if row.RuleID != "" {
		rule, err := in.store.GetFeedRule(ctx, row.TenantID, row.RuleID)
		if err != nil || rule.RetiredAt != nil {
			out.Skipped++
			return err
		}
		next, matched, err := in.evaluateRule(ctx, ev, rule)
		if err != nil {
			return err
		}
		if !matched {
			out.Skipped++
			return nil
		}
		updated, err := in.store.UpdateFeedIntake(ctx, row.TenantID, row.IntakeID, next, actor)
		if err != nil {
			return err
		}
		if updated.Outcome == domain.FeedClockStarted {
			out.Started++
		} else {
			out.StillGap++
		}
		return nil
	}
	rules, err := in.store.FeedRulesForEvent(ctx, ev.tenantID, ev.sourceService, ev.eventType)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		out.StillGap++
		return nil
	}
	res, err := in.applyRules(ctx, ev, rules, actor)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(rules))
	for _, r := range rules {
		ids = append(ids, r.RuleID)
	}
	if res.Matched == 0 {
		out.StillGap++
		return nil
	}
	out.Started += res.Started
	out.Superseded++
	_, err = in.store.UpdateFeedIntake(ctx, row.TenantID, row.IntakeID, domain.FeedIntake{Outcome: domain.FeedSuperseded,
		Detail: map[string]any{"why": "evaluated under the rules configured since", "rule_ids": ids}}, actor)
	return err
}

// ── consumer loop ────────────────────────────────────────────────────────────

// Run consumes the register topics until ctx ends, retrying an event until it is applied (the intake is replay-safe:
// an (event, rule) is recorded once and a clock is started once per idempotency key).
func (in *Intake) Run(ctx context.Context, reader *kafka.Reader) {
	defer func() { _ = reader.Close() }()
	for {
		msg, err := reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			in.log.Error("register feed: fetch failed", zap.Error(err))
			time.Sleep(time.Second)
			continue
		}
		for {
			if _, err := in.Handle(ctx, msg.Value); err == nil {
				break
			} else {
				in.log.Error("register feed: event not applied; retrying", zap.Error(err))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
		}
		if err := reader.CommitMessages(ctx, msg); err != nil && ctx.Err() == nil {
			in.log.Error("register feed: commit failed (the event will be redelivered and de-duplicated)", zap.Error(err))
		}
	}
}
