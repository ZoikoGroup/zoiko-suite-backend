package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

// mapPgError translates the Postgres failures that are really caller mistakes
// into domain errors, so they stop arriving at the handler as "the store is
// unavailable".
//
// fiscal_period_id is a uuid column, so a mistyped id compared against it dies
// inside the driver as SQLSTATE 22P02 before any row is examined — and used to
// reach the caller as 503 store_unavailable, a status that sends an operator to
// look at infrastructure over what is a typo in a URL. A period id that cannot
// be a UUID names no period, which is exactly what "not found" means. Same fix,
// same reasoning, as accounts-payable-svc and general-ledger-svc.
//
// A violated sod_* constraint (migration 000021) is a maker-checker refusal,
// not an outage: the handler checks first, so reaching the database means a
// race or a caller the handler does not front, and either way the answer is
// ErrSelfApproval.
func mapPgError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		return domain.ErrFiscalPeriodNotFound
	}
	if errors.As(err, &pgErr) && pgErr.Code == "23514" && strings.HasPrefix(pgErr.ConstraintName, "sod_") {
		return domain.ErrSelfApproval
	}
	// Migration 000022's journal-currency guards.
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.ConstraintName == "journal_currency_required":
			return domain.ErrCurrencyCodeMissing
		case pgErr.ConstraintName == "journal_currency_immutable":
			return domain.ErrCurrencyCodeImmutable
		case strings.HasSuffix(pgErr.ConstraintName, "_currency_format"):
			return domain.ErrInvalidCurrencyCode
		}
	}
	return err
}

type PgStore struct {
	pool        *pgxpool.Pool
	log         *zap.Logger
	eventRegion string
	// exceptionReperformFrom (ZS-FIN-CTO-003 Q15, FINCLOSE_EXCEPTION_REPERFORM_FROM): an ACC-06 EXCEPTION run recorded on
	// or after it is not certified. Zero is off.
	exceptionReperformFrom time.Time
}

// Option configures a PgStore.
type Option func(*PgStore)

// WithEventRegion sets the residency region carried by emitted events
// (config EVENT_RESIDENCY_REGION).
func WithEventRegion(region string) Option {
	return func(s *PgStore) { s.eventRegion = region }
}

// WithExceptionReperformFrom sets the approved cut-over from which an EXCEPTION run must be reperformed, not certified.
func WithExceptionReperformFrom(from time.Time) Option {
	return func(s *PgStore) { s.exceptionReperformFrom = from }
}

func New(pool *pgxpool.Pool, log *zap.Logger, opts ...Option) *PgStore {
	s := &PgStore{pool: pool, log: log}
	for _, o := range opts {
		o(s)
	}
	return s
}

// tenantOf is the value for the explicit tenant_id predicate every query carries (tracker XC-13). RLS alone is not
// enough: the runtime may connect as a role that bypasses it. withRLS is the only way this store opens a transaction,
// and every caller passes it this same context tenant, so the predicate and app.tenant_id always agree. An empty tenant
// matches no row: a missing tenant fails closed.
func tenantOf(ctx context.Context) string { return svcmiddleware.TenantFromContext(ctx) }

// withRLS runs a query block under the specified tenant RLS context.
func (s *PgStore) withRLS(ctx context.Context, tenantID string, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// Inject tenant context into the session configuration
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("set tenant context: %w", err)
	}

	if err := fn(tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// enqueuePeriodEvent writes one period lifecycle event to the transactional
// outbox inside tx, the transaction that made the change it reports.
//
// fact is the past-tense lifecycle fact, kebab-case (closed, reopened,
// soft-closed, close-review-started, reopen-requested, reopen-rejected,
// subledger-control-exception) — envelope.New rejects an underscore in the
// canonical type. legacyType is the pre-standard event_type existing
// consumers filter on (ZS-EVENT-001 §6.1 requires producers to "remain
// backward compatible with active consumers during contract migration");
// without it, every consumer reading this service's legacy event_type field
// silently sees the new canonical string instead the moment this method
// replaced the old Publisher's direct Kafka write.
// The canonical type is com.zoikosuite.accounting.period.<fact> (ZS-EVENT-001 §5.1).
func (s *PgStore) enqueuePeriodEvent(ctx context.Context, tx pgx.Tx, fact, legacyType, tenantID, legalEntityID, periodID, actorID, correlationID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting.period." + fact,
		LegacyType:      legacyType,
		Service:         "financial-close-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "fiscal-period",
		AggregateID:     periodID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build period.%s event: %w", fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue period.%s event: %w", fact, err)
	}
	return nil
}

// enqueueAccrualEvent writes one ACC-07 accrual fact (tracker PC-03a, §23 "ACC-07 | AccrualCreated;
// AccrualApproved; AccrualRecognitionDue; AccrualRecognized; AccrualReversed") to the outbox inside tx, the
// transaction that made it true: com.zoikosuite.accounting.accrual-schedule.<fact>, aggregate the schedule. The
// caller's correlation id comes from the context (svcmiddleware.WithCorrelationID). No legacy type: these events are
// new, so no consumer filters on an older name. AccrualRecognitionDue has no event: nothing in this service marks a
// period due (recognition is run by the caller), the same reading A12 took for ACC-09's AllocationDue.
func (s *PgStore) enqueueAccrualEvent(ctx context.Context, tx pgx.Tx, fact, tenantID, legalEntityID, scheduleID, actorID string, data map[string]any) error {
	return s.enqueueScheduleEvent(ctx, tx, "accrual-schedule", fact, tenantID, legalEntityID, scheduleID, actorID, data)
}

// enqueuePrepaymentEvent writes one ACC-08 prepayment fact (tracker PC-03b, ACC-08 "Events produced:
// RecognitionScheduleCreated; RecognitionPeriodPosted; RecognitionScheduleModified; RecognitionScheduleCompleted") to
// the outbox inside tx, the transaction that made it true: com.zoikosuite.accounting.prepayment-schedule.<fact>, one of
// created, period-posted, future-periods-amended (the spec's RecognitionScheduleModified; §27 forbids the generic verb),
// completed and terminated. "terminated" is not in the spec's list; it is the other way a schedule ends, and the one that
// can leave a balance written off (SPEC_DEVIATIONS B34).
func (s *PgStore) enqueuePrepaymentEvent(ctx context.Context, tx pgx.Tx, fact, tenantID, legalEntityID, scheduleID, actorID string, data map[string]any) error {
	return s.enqueueScheduleEvent(ctx, tx, "prepayment-schedule", fact, tenantID, legalEntityID, scheduleID, actorID, data)
}

// enqueueScheduleEvent is the shared body: com.zoikosuite.accounting.<aggregate>.<fact>, aggregate id the schedule,
// correlation id from the context.
func (s *PgStore) enqueueScheduleEvent(ctx context.Context, tx pgx.Tx, aggregate, fact, tenantID, legalEntityID, scheduleID, actorID string, data map[string]any) error {
	return s.enqueueFact(ctx, tx, aggregate, fact, tenantID, legalEntityID, scheduleID, svcmiddleware.CorrelationIDFromContext(ctx), actorID, data)
}

// factSchemaVersion is the payload schema version of com.zoikosuite.accounting.<aggregate>.<fact> (contracts/events):
// 1.1.0 for prepayment-schedule.future-periods-amended since PC-06 (amendment approval) and control-run.started since
// PC-05 D3 (population_assertion), 1.0.0 otherwise. PC-06a's re-spread fields bring the two future-periods-amended facts to
// 1.1.0 (accrual) and 1.2.0 (prepayment). close-gate-mode.approved is 1.1.0 since TR-05c4 (the TREASURY_TRANSFER gate).
func factSchemaVersion(aggregate, fact string) string {
	switch aggregate + "." + fact {
	case "accrual-schedule.future-periods-amended":
		return "1.1.0"
	case "prepayment-schedule.future-periods-amended":
		return "1.2.0"
	case "control-run.started": // 1.2.0: PC-05a's engine projection fields
		return "1.2.0"
	case "close-gate-mode.approved": // 1.1.0: TR-05c4's TREASURY_TRANSFER gate
		return "1.1.0"
	}
	return "1.0.0"
}

// enqueueFact writes com.zoikosuite.accounting.<aggregate>.<fact> for aggregateID to the outbox inside tx.
func (s *PgStore) enqueueFact(ctx context.Context, tx pgx.Tx, aggregate, fact, tenantID, legalEntityID, aggregateID, correlationID, actorID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting." + aggregate + "." + fact,
		Service:         "financial-close-svc",
		SchemaVersion:   factSchemaVersion(aggregate, fact),
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   aggregate,
		AggregateID:     aggregateID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s.%s event: %w", aggregate, fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue %s.%s event: %w", aggregate, fact, err)
	}
	return nil
}

// prepaymentFacts is what every prepayment event reads back from the rows themselves: amounts as exact NUMERIC text,
// never a formatted float. recognized is every recognition recorded so far (a termination settlement included);
// remaining is total less recognized.
type prepaymentFacts struct {
	legalEntityID, total, currency, recognized, remaining string
	periodCount                                           int
	version                                               int64
}

func prepaymentScheduleFacts(ctx context.Context, tx pgx.Tx, tenantID, scheduleID string) (f prepaymentFacts, err error) {
	err = tx.QueryRow(ctx, `
		SELECT s.legal_entity_id, s.total_amount::text, COALESCE(s.currency_code, ''), s.period_count, s.version,
		       COALESCE(r.total, 0)::numeric(18,2)::text, (s.total_amount - COALESCE(r.total, 0))::numeric(18,2)::text
		  FROM prepayment_schedules s
		  LEFT JOIN LATERAL (
		       SELECT SUM(i.recognized_amount) AS total FROM prepayment_recognition_instances i
		        WHERE i.tenant_id = s.tenant_id AND i.schedule_id = s.schedule_id) r ON true
		 WHERE s.tenant_id = $1 AND s.schedule_id = $2`, tenantID, scheduleID).
		Scan(&f.legalEntityID, &f.total, &f.currency, &f.periodCount, &f.version, &f.recognized, &f.remaining)
	return f, err
}

// accrualScheduleFacts reads, inside tx, what every accrual event names about its schedule: the legal entity, the
// exact total (NUMERIC text, never through a float) and the currency.
func accrualScheduleFacts(ctx context.Context, tx pgx.Tx, tenantID, scheduleID string) (legalEntityID, totalAmount, currency string, err error) {
	err = tx.QueryRow(ctx, `
		SELECT legal_entity_id, total_amount::text, COALESCE(currency_code, '')
		  FROM accrual_schedules WHERE tenant_id = $1 AND schedule_id = $2`, tenantID, scheduleID).Scan(&legalEntityID, &totalAmount, &currency)
	return legalEntityID, totalAmount, currency, err
}

// CreateFiscalPeriod inserts a fiscal period header in OPEN status.
//
// Idempotent on the existing (tenant_id, legal_entity_id, period_name)
// unique constraint: a retried call (e.g. a client timeout on a POST that
// actually succeeded server-side) resolves to the ORIGINAL period — mutating
// *fp in place to reflect it — rather than erroring out as a 503 (the
// previous behavior: any constraint violation was reported identically to
// a genuine store outage). Returns created=false when the row already
// existed. Two distinct periods can never legitimately share a name for
// the same legal entity, so this collision is always a safe one to treat
// as a replay.
func (s *PgStore) CreateFiscalPeriod(ctx context.Context, fp *domain.FiscalPeriod) (created bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}

	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO fiscal_periods (
				fiscal_period_id, tenant_id, legal_entity_id, period_name, period_start, period_end, close_status
			) VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (tenant_id, legal_entity_id, period_name) DO NOTHING
		`, fp.FiscalPeriodID, tenantID, fp.LegalEntityID, fp.PeriodName, fp.PeriodStart, fp.PeriodEnd, fp.CloseStatus)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			row := tx.QueryRow(ctx, `
				SELECT fiscal_period_id, period_start, period_end, close_status, close_locked_at, evidence_document_id
				FROM fiscal_periods WHERE tenant_id = $1 AND legal_entity_id = $2 AND period_name = $3
			`, tenantID, fp.LegalEntityID, fp.PeriodName)
			if err := row.Scan(&fp.FiscalPeriodID, &fp.PeriodStart, &fp.PeriodEnd, &fp.CloseStatus, &fp.CloseLockedAt, &fp.EvidenceDocumentID); err != nil {
				return err
			}
			created = false
			return nil
		}
		created = true
		return nil
	})
	return created, err
}

func (s *PgStore) GetFiscalPeriod(ctx context.Context, id string) (*domain.FiscalPeriod, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var fp domain.FiscalPeriod
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT `+fiscalPeriodColumns+`
			FROM fiscal_periods WHERE fiscal_period_id = $1 AND tenant_id = $2
		`, id, tenantID).Scan(
			&fp.FiscalPeriodID, &fp.TenantID, &fp.LegalEntityID, &fp.PeriodName, &fp.PeriodStart, &fp.PeriodEnd, &fp.CloseStatus, &fp.CloseLockedAt, &fp.EvidenceDocumentID, &fp.ReopenedAt, &fp.ReopenExpiresAt,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrFiscalPeriodNotFound
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	return &fp, nil
}

func (s *PgStore) GetFiscalPeriodByName(ctx context.Context, legalEntityID, name string) (*domain.FiscalPeriod, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var fp domain.FiscalPeriod
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT `+fiscalPeriodColumns+`
			FROM fiscal_periods WHERE legal_entity_id = $1 AND period_name = $2 AND tenant_id = $3
		`, legalEntityID, name, tenantID).Scan(
			&fp.FiscalPeriodID, &fp.TenantID, &fp.LegalEntityID, &fp.PeriodName, &fp.PeriodStart, &fp.PeriodEnd, &fp.CloseStatus, &fp.CloseLockedAt, &fp.EvidenceDocumentID, &fp.ReopenedAt, &fp.ReopenExpiresAt,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrFiscalPeriodNotFound
	}
	if err != nil {
		return nil, err
	}
	return &fp, nil
}

func (s *PgStore) ListFiscalPeriods(ctx context.Context, legalEntityID string) ([]domain.FiscalPeriod, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var out []domain.FiscalPeriod
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+fiscalPeriodColumns+`
			FROM fiscal_periods WHERE legal_entity_id = $1 AND tenant_id = $2
			ORDER BY period_start DESC
		`, legalEntityID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var fp domain.FiscalPeriod
			if err := rows.Scan(
				&fp.FiscalPeriodID, &fp.TenantID, &fp.LegalEntityID, &fp.PeriodName, &fp.PeriodStart, &fp.PeriodEnd, &fp.CloseStatus, &fp.CloseLockedAt, &fp.EvidenceDocumentID, &fp.ReopenedAt, &fp.ReopenExpiresAt,
			); err != nil {
				return err
			}
			out = append(out, fp)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// fiscalPeriodColumns are read in the order every fiscal-period scan expects.
const fiscalPeriodColumns = `fiscal_period_id, tenant_id, legal_entity_id, period_name, period_start, period_end,
	close_status, close_locked_at, evidence_document_id, reopened_at, reopen_expires_at`

// ApplyPeriodTransition moves a period to u.To, but only from one of
// allowedFrom, and records the transition in the same transaction.
//
// The period row is locked (FOR UPDATE) for the whole transaction, so two
// commands racing the same period serialise: the second sees the state the
// first left and is refused if its transition no longer applies — rather
// than both "succeeding" against the state they each read earlier.
//
// If fact is non-empty, a period lifecycle event is enqueued to the
// transactional outbox in the same transaction (e.g. "soft_closed",
// "close_review_started", "reopened", "reclosed").
func (s *PgStore) ApplyPeriodTransition(ctx context.Context, id string, allowedFrom []string, u domain.PeriodUpdate, fact, legacyType, correlationID, actorID string) (*domain.FiscalPeriod, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.FiscalPeriod
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		fp, err := s.applyPeriodTransition(ctx, tx, tenantID, id, allowedFrom, u, fact, legacyType, correlationID, actorID)
		out = fp
		return err
	})
	if err != nil {
		return out, mapPgError(err)
	}
	return out, nil
}

func (s *PgStore) applyPeriodTransition(ctx context.Context, tx pgx.Tx, tenantID, id string, allowedFrom []string, u domain.PeriodUpdate, fact, legacyType, correlationID, actorID string) (*domain.FiscalPeriod, error) {
	var fp domain.FiscalPeriod
	err := tx.QueryRow(ctx, `SELECT `+fiscalPeriodColumns+`
		FROM fiscal_periods WHERE fiscal_period_id = $1 AND tenant_id = $2 FOR UPDATE`, id, tenantID).Scan(
		&fp.FiscalPeriodID, &fp.TenantID, &fp.LegalEntityID, &fp.PeriodName, &fp.PeriodStart, &fp.PeriodEnd,
		&fp.CloseStatus, &fp.CloseLockedAt, &fp.EvidenceDocumentID, &fp.ReopenedAt, &fp.ReopenExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrFiscalPeriodNotFound
	}
	if err != nil {
		return nil, err
	}
	allowed := false
	for _, from := range allowedFrom {
		allowed = allowed || fp.CloseStatus == from
	}
	if !allowed {
		return &fp, domain.ErrInvalidPeriodTransition
	}
	from := fp.CloseStatus

	fp.CloseStatus = u.To
	if u.LockedAt != nil {
		fp.CloseLockedAt = u.LockedAt
	}
	if u.EvidenceDocID != nil {
		fp.EvidenceDocumentID = u.EvidenceDocID
	}
	if u.ReopenedAt != nil {
		fp.ReopenedAt, fp.ReopenExpiresAt = u.ReopenedAt, u.ReopenExpiresAt
	}
	if u.ClearReopen {
		fp.ReopenedAt, fp.ReopenExpiresAt = nil, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE fiscal_periods
		   SET close_status = $3, close_locked_at = $4, evidence_document_id = $5,
		       reopened_at = $6, reopen_expires_at = $7
		 WHERE fiscal_period_id = $1 AND tenant_id = $2`,
		id, tenantID, fp.CloseStatus, fp.CloseLockedAt, fp.EvidenceDocumentID, fp.ReopenedAt, fp.ReopenExpiresAt); err != nil {
		return nil, err
	}
	var requestID any
	if u.ReopenRequestID != "" {
		requestID = u.ReopenRequestID
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO period_state_transitions (transition_id, tenant_id, fiscal_period_id, from_state, to_state,
		    principal_id, reason, reopen_request_id, occurred_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		uuid.NewString(), tenantID, id, from, u.To, u.PrincipalID, u.Reason, requestID, u.At); err != nil {
		return nil, err
	}
	// Enqueue period lifecycle event if requested.
	if fact != "" {
		if err := s.enqueuePeriodEvent(ctx, tx, fact, legacyType, tenantID, fp.LegalEntityID, id, actorID, correlationID, map[string]any{
			"tenant_id":        tenantID,
			"legal_entity_id":  fp.LegalEntityID,
			"fiscal_period_id": id,
			"period_name":      fp.PeriodName,
			"from_state":       from,
			"to_state":         u.To,
			"reason":           u.Reason,
			"timestamp":        time.Now().UTC(),
		}); err != nil {
			return nil, err
		}
	}
	return &fp, nil
}

// loadFiscalPeriodTx reads one period inside tx — the tx-scoped counterpart
// of GetFiscalPeriod, for use as a transitionWithClaim load callback.
func loadFiscalPeriodTx(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.FiscalPeriod, error) {
	var fp domain.FiscalPeriod
	err := tx.QueryRow(ctx, `
		SELECT `+fiscalPeriodColumns+`
		FROM fiscal_periods WHERE fiscal_period_id = $1 AND tenant_id = $2
	`, id, tenantID).Scan(
		&fp.FiscalPeriodID, &fp.TenantID, &fp.LegalEntityID, &fp.PeriodName, &fp.PeriodStart, &fp.PeriodEnd,
		&fp.CloseStatus, &fp.CloseLockedAt, &fp.EvidenceDocumentID, &fp.ReopenedAt, &fp.ReopenExpiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrFiscalPeriodNotFound
	}
	return &fp, err
}

// periodTransitionWithClaim is ApplyPeriodTransition with an
// Idempotency-Key claimed in the same transaction (SPEC_DEVIATIONS A11) —
// the shared implementation behind StartSoftCloseTransition and
// EnterCloseReviewTransition below, the two simple, single-UPDATE period
// transitions this pass closes. HardClosePeriod/ReclosePeriod and the
// reopen commands keep calling the unclaimed ApplyPeriodTransition — their
// readiness checks, kernel sealing and evidence signing make a correct
// idempotency boundary a separate, larger design question.
//
// On a refused transition (ErrInvalidPeriodTransition), the period as it
// actually stands is still returned — same contract ApplyPeriodTransition
// itself gives — so the caller can report "the period is X, this needs Y"
// without a second read, and so this method never has to distinguish "no
// result" from "refused" the way a bare error would.
func (s *PgStore) periodTransitionWithClaim(ctx context.Context, id string, allowedFrom []string, u domain.PeriodUpdate,
	fact, legacyType, correlationID, actorID, command, idempotencyKey, requestHash string) (fp *domain.FiscalPeriod, replay bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, false, domain.ErrIdentityMissing
	}
	var result *domain.FiscalPeriod
	replay, err = s.transitionWithClaim(ctx, idempotencyKey, command, requestHash, targetFiscalPeriod, id,
		func(tx pgx.Tx) error {
			out, applyErr := s.applyPeriodTransition(ctx, tx, tenantID, id, allowedFrom, u, fact, legacyType, correlationID, actorID)
			result = out
			return applyErr
		},
		func(tx pgx.Tx, pid string) error {
			out, loadErr := loadFiscalPeriodTx(ctx, tx, tenantID, pid)
			if loadErr != nil {
				return loadErr
			}
			result = out
			return nil
		})
	return result, replay, mapPgError(err)
}

// StartSoftCloseTransition moves a period OPEN -> SOFT_CLOSE, claiming
// idempotencyKey in the same transaction (SPEC_DEVIATIONS A11). u.To is set
// here, not by the caller: this method's whole point is that it is always
// this one target state.
func (s *PgStore) StartSoftCloseTransition(ctx context.Context, id string, u domain.PeriodUpdate, fact, legacyType, correlationID, actorID, idempotencyKey, requestHash string) (*domain.FiscalPeriod, bool, error) {
	u.To = domain.PeriodSoftClose
	return s.periodTransitionWithClaim(ctx, id, []string{domain.PeriodOpen}, u, fact, legacyType, correlationID, actorID, CommandStartSoftClose, idempotencyKey, requestHash)
}

// EnterCloseReviewTransition moves a period SOFT_CLOSE -> CLOSE_REVIEW,
// claiming idempotencyKey in the same transaction (SPEC_DEVIATIONS A11).
// u.To is set here, not by the caller, for the same reason as above.
func (s *PgStore) EnterCloseReviewTransition(ctx context.Context, id string, u domain.PeriodUpdate, fact, legacyType, correlationID, actorID, idempotencyKey, requestHash string) (*domain.FiscalPeriod, bool, error) {
	u.To = domain.PeriodCloseReview
	return s.periodTransitionWithClaim(ctx, id, []string{domain.PeriodSoftClose}, u, fact, legacyType, correlationID, actorID, CommandEnterCloseReview, idempotencyKey, requestHash)
}

// CreateReopenEvent inserts one permanent, append-only reopen record — a
// database trigger (migration 000003) rejects any UPDATE/DELETE on this
// table at the schema level, not just in application code.
func (s *PgStore) CreateReopenEvent(ctx context.Context, event *domain.PeriodReopenEvent) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO period_reopen_events (
				reopen_event_id, tenant_id, fiscal_period_id, reason, reopened_by_principal_id, reopened_at
			) VALUES ($1, $2, $3, $4, $5, $6)
		`, event.ReopenEventID, tenantID, event.FiscalPeriodID, event.Reason, event.ReopenedByPrincipalID, event.ReopenedAt)
		return err
	})
}

func (s *PgStore) CreateCloseEvidence(ctx context.Context, evidence *domain.CloseEvidence, correlationID, actorID string, periodName, legalEntityID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO close_evidences (
				evidence_id, tenant_id, fiscal_period_id, trial_balance_hash, signature, generated_at,
				reliance_manifest, reliance_hash, reliance_signature, signing_key_id
			) VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), NULLIF($9, ''), NULLIF($10, ''))
		`, evidence.EvidenceID, tenantID, evidence.FiscalPeriodID, evidence.TrialBalanceHash, evidence.Signature, evidence.GeneratedAt,
			evidence.RelianceManifest, evidence.RelianceHash, evidence.RelianceSignature, evidence.SigningKeyID)
		if err != nil {
			return err
		}
		// Enqueue period.closed event with evidence details.
		if err := s.enqueuePeriodEvent(ctx, tx, "closed", "period.closed", tenantID, legalEntityID, evidence.FiscalPeriodID, actorID, correlationID, map[string]any{
			"tenant_id":            tenantID,
			"legal_entity_id":      legalEntityID,
			"fiscal_period_id":     evidence.FiscalPeriodID,
			"period_name":          periodName,
			"evidence_document_id": evidence.EvidenceID,
			"trial_balance_hash":   evidence.TrialBalanceHash,
			"timestamp":            time.Now().UTC(),
		}); err != nil {
			return err
		}
		return nil
	})
}

// CreateControlRun persists one ACC-06 subledger-to-GL reconciliation
// result — append-only, see migration 000004's doc comment.
// If the run's status is EXCEPTION, enqueues a period.subledger_control_exception event.
func (s *PgStore) CreateControlRun(ctx context.Context, run *domain.SubledgerControlRun, correlationID, actorID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error { return s.insertControlRun(ctx, tx, run, correlationID, actorID) })
}

// insertControlRun writes one control run (and, for an EXCEPTION, its event and open exception) in tx. Shared by CreateControlRun and
// the claimed CreateControlRunClaimed.
//
// Tracker PC-04 (A1): every run of one control (entity, period, subledger, book) takes that control's lock first, and a run
// started on its own must pass domain.ControlStartBlock against the latest run, so a break cannot be superseded by running
// the control again. A reperformance (ReperformanceOfRunID set) is checked by ReperformControlRunClaimed instead. Every run
// publishes com.zoikosuite.accounting.control-run.started (ACC-06 AccountingControlRunStarted).
func (s *PgStore) insertControlRun(ctx context.Context, tx pgx.Tx, run *domain.SubledgerControlRun, correlationID, actorID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if err := controlKeyLock(ctx, tx, tenantID, run.LegalEntityID, run.FiscalPeriod, run.Subledger, run.BookID); err != nil {
		return err
	}
	latest, exc, reperformed, err := latestControlRunState(ctx, tx, tenantID, run.LegalEntityID, run.FiscalPeriod, run.Subledger, run.BookID)
	if err != nil {
		return err
	}
	// An engine projection (tracker PC-05a) mirrors the engine, which owns the control's exceptions and reperformance
	// (ZS-FIN-CTO-002 D2): a new projection is never blocked by an ACC-06 break, and opens no ACC-06 exception.
	if run.ReperformanceOfRunID == "" && run.Engine == nil {
		if err := domain.ControlStartBlock(latest, exc, reperformed); err != nil {
			return err
		}
	}
	assertion := domain.PopulationNotAsserted
	var eng engineColumns
	if run.Engine != nil {
		assertion = run.PopulationAssertion
		var err error
		if eng, err = engineColumnValues(run.Engine); err != nil {
			return err
		}
	}
	// The close gate and the checks above take a control's latest run by run_at. A run recorded now must be that latest run,
	// even when this instance's clock is behind the one that recorded the previous run, so it is placed one microsecond
	// (run_at's precision) after it instead. run_at is stored to the microsecond, so it is compared at that precision.
	run.RunAt = run.RunAt.Truncate(time.Microsecond)
	if latest != nil && !run.RunAt.After(latest.RunAt) {
		run.RunAt = latest.RunAt.Add(time.Microsecond)
	}
	{
		_, err := tx.Exec(ctx, `
			INSERT INTO subledger_control_runs (
				control_run_id, tenant_id, legal_entity_id, fiscal_period, subledger,
				control_account_code, subledger_total_amount, gl_control_balance_amount,
				difference_amount, status, run_at, run_by_principal_id, book_id, reperformance_of_run_id, population_assertion,
				engine_run_id, engine_control_code, engine_rule_version, engine_rule_digest, engine_lifecycle_state,
				engine_result_state, engine_certification_state, engine_run_version, engine_prior_run_id, engine_populations
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NULLIF($13, ''), NULLIF($14, '')::uuid, $15,
				$16, $17, $18, $19, $20, $21, $22, $23, $24, $25)
		`, run.ControlRunID, tenantID, run.LegalEntityID, run.FiscalPeriod, run.Subledger,
			run.ControlAccountCode, run.SubledgerTotalAmount, run.GLControlBalanceAmount,
			run.DifferenceAmount, run.Status, run.RunAt, run.RunByPrincipalID, run.BookID, run.ReperformanceOfRunID,
			assertion, eng.runID, eng.code, eng.ruleVersion, eng.ruleDigest, eng.lifecycle, eng.result, eng.cert, eng.version,
			eng.prior, eng.populations)
		if err != nil {
			return err
		}
		started := map[string]any{
			"control_run_id":          run.ControlRunID,
			"legal_entity_id":         run.LegalEntityID,
			"fiscal_period":           run.FiscalPeriod,
			"subledger":               run.Subledger,
			"book_id":                 run.BookID,
			"control_account_code":    run.ControlAccountCode,
			"reperformance_of_run_id": run.ReperformanceOfRunID,
			"run_by_principal_id":     run.RunByPrincipalID,
			"started_at":              run.RunAt,
			"population_assertion":    assertion,
		}
		// PC-05a (schema 1.2.0): the engine run an AP or AR run mirrors; absent for a run ACC-06 measured itself.
		if run.Engine != nil {
			started["engine"] = run.Engine
		}
		if err := s.enqueueFact(ctx, tx, "control-run", "started", tenantID, run.LegalEntityID, run.ControlRunID, correlationID, actorID, started); err != nil {
			return err
		}
		// Enqueue subledger control exception event if status is EXCEPTION. An engine projection's exception is the
		// engine's: it is handled there (ZS-FIN-CTO-002 D2), so ACC-06 opens none.
		if run.Status == "EXCEPTION" && run.Engine == nil {
			if err := s.enqueuePeriodEvent(ctx, tx, "subledger-control-exception", "subledger.control.exception", tenantID, run.LegalEntityID, run.ControlRunID, actorID, correlationID, map[string]any{
				"control_run_id":            run.ControlRunID,
				"tenant_id":                 run.TenantID,
				"legal_entity_id":           run.LegalEntityID,
				"fiscal_period":             run.FiscalPeriod,
				"subledger":                 run.Subledger,
				"control_account_code":      run.ControlAccountCode,
				"subledger_total_amount":    run.SubledgerTotalAmount,
				"gl_control_balance_amount": run.GLControlBalanceAmount,
				"difference_amount":         run.DifferenceAmount,
				"timestamp":                 time.Now().UTC(),
			}); err != nil {
				return err
			}
			// ACC-06 governance (migration 000025): a run that lands
			// EXCEPTION gets its own resolution-workflow companion row,
			// OPEN until AssignException/RecordResolution move it.
			if _, err := tx.Exec(ctx, `
				INSERT INTO control_exceptions (
					control_exception_id, tenant_id, control_run_id, legal_entity_id,
					fiscal_period, subledger, book_id, status, created_at
				) VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8, $9)
			`, uuid.NewString(), tenantID, run.ControlRunID, run.LegalEntityID,
				run.FiscalPeriod, run.Subledger, run.BookID, domain.ControlExceptionStatusOpen, run.RunAt); err != nil {
				return err
			}
		}
		return nil
	}
}

const subledgerControlRunColumns = `
	control_run_id, tenant_id, legal_entity_id, fiscal_period, subledger,
	control_account_code, subledger_total_amount, gl_control_balance_amount,
	difference_amount, status, run_at, run_by_principal_id, COALESCE(book_id, ''),
	certification_status, certified_at, certified_by_principal_id, COALESCE(certification_note, ''),
	COALESCE(reperformance_of_run_id::text, ''), population_assertion,
	engine_run_id, COALESCE(engine_control_code, ''), COALESCE(engine_rule_version, 0), COALESCE(engine_rule_digest, ''),
	COALESCE(engine_lifecycle_state, ''), COALESCE(engine_result_state, ''), COALESCE(engine_certification_state, ''),
	COALESCE(engine_run_version, 0), COALESCE(engine_prior_run_id, ''), engine_populations`

func scanSubledgerControlRun(row pgx.Row) (*domain.SubledgerControlRun, error) {
	var run domain.SubledgerControlRun
	var engineRunID *string
	var eng domain.EngineProjection
	var pops []byte
	if err := row.Scan(
		&run.ControlRunID, &run.TenantID, &run.LegalEntityID, &run.FiscalPeriod, &run.Subledger,
		&run.ControlAccountCode, &run.SubledgerTotalAmount, &run.GLControlBalanceAmount,
		&run.DifferenceAmount, &run.Status, &run.RunAt, &run.RunByPrincipalID, &run.BookID,
		&run.CertificationStatus, &run.CertifiedAt, &run.CertifiedByPrincipalID, &run.CertificationNote,
		&run.ReperformanceOfRunID, &run.PopulationAssertion,
		&engineRunID, &eng.ControlCode, &eng.RuleVersion, &eng.RuleDigest, &eng.LifecycleState, &eng.ResultState,
		&eng.CertificationState, &eng.RunVersion, &eng.PriorRunID, &pops,
	); err != nil {
		return nil, err
	}
	if engineRunID != nil {
		eng.EngineRunID = *engineRunID
		if err := json.Unmarshal(pops, &eng.Populations); err != nil {
			return nil, fmt.Errorf("decode engine populations of control run %s: %w", run.ControlRunID, err)
		}
		run.Engine = &eng
	}
	return &run, nil
}

// controlKeyLock serialises, in tx, every start and reperformance of one control: entity, period, subledger and book
// (tracker PC-04). Without it two starts could both read a latest run that does not block and both be recorded, or a
// start could slip in between a reperformance's check and its insert.
func controlKeyLock(ctx context.Context, tx pgx.Tx, tenantID, legalEntityID, fiscalPeriod, subledger, bookID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('acc06-control|' || $1 || '|' || $2 || '|' || $3 || '|' || $4 || '|' || $5, 0))`,
		tenantID, legalEntityID, fiscalPeriod, subledger, bookID)
	return err
}

// latestControlRunState reads, in tx, the control's latest run for the period (the one the close gate counts: latest
// run_at, then highest id), its exception and whether another run already reperformed it. latest is nil when the control
// has no run for the period.
func latestControlRunState(ctx context.Context, tx pgx.Tx, tenantID, legalEntityID, fiscalPeriod, subledger, bookID string) (*domain.SubledgerControlRun, *domain.ControlException, bool, error) {
	latest, err := scanSubledgerControlRun(tx.QueryRow(ctx, `
		SELECT `+subledgerControlRunColumns+` FROM subledger_control_runs
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND fiscal_period = $3 AND subledger = $4 AND COALESCE(book_id, '') = $5
		ORDER BY run_at DESC, control_run_id DESC LIMIT 1
	`, tenantID, legalEntityID, fiscalPeriod, subledger, bookID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	exc, reperformed, err := controlRunFollowUps(ctx, tx, tenantID, latest.ControlRunID)
	return latest, exc, reperformed, err
}

// controlRunFollowUps reads, in tx, a run's exception (nil if it has none) and whether another run reperformed it.
func controlRunFollowUps(ctx context.Context, tx pgx.Tx, tenantID, controlRunID string) (*domain.ControlException, bool, error) {
	exc, err := scanControlException(tx.QueryRow(ctx, `SELECT `+controlExceptionColumns+` FROM control_exceptions
		WHERE tenant_id = $1 AND control_run_id = $2`, tenantID, controlRunID))
	if errors.Is(err, pgx.ErrNoRows) {
		exc, err = nil, nil
	}
	if err != nil {
		return nil, false, err
	}
	var reperformed bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM subledger_control_runs WHERE tenant_id = $1 AND reperformance_of_run_id = $2)`,
		tenantID, controlRunID).Scan(&reperformed)
	return exc, reperformed, err
}

// ControlStartBlocker answers, before a run measures anything, whether a new run of this control would be refused
// (domain.ControlStartBlock, tracker PC-04). insertControlRun checks again under the control's lock; this is so a refused
// start neither calls the subledger and ledger services nor compiles a trial balance.
func (s *PgStore) ControlStartBlocker(ctx context.Context, legalEntityID, fiscalPeriod, subledger, bookID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		latest, exc, reperformed, err := latestControlRunState(ctx, tx, tenantID, legalEntityID, fiscalPeriod, subledger, bookID)
		if err != nil {
			return err
		}
		return domain.ControlStartBlock(latest, exc, reperformed)
	})
}

// ControlReperformBlocker answers, before a reperformance measures anything, whether ReperformControl would refuse
// controlRunID (domain.ControlReperformBlock); ReperformControlRunClaimed checks again under the control's lock.
func (s *PgStore) ControlReperformBlocker(ctx context.Context, controlRunID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		run, err := scanSubledgerControlRun(tx.QueryRow(ctx, `SELECT `+subledgerControlRunColumns+` FROM subledger_control_runs
			WHERE tenant_id = $1 AND control_run_id = $2`, tenantID, controlRunID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNoControlRunForScope
		}
		if err != nil {
			return err
		}
		return controlReperformCheck(ctx, tx, tenantID, run)
	})
}

// controlReperformCheck applies domain.ControlReperformBlock to run in tx.
func controlReperformCheck(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.SubledgerControlRun) error {
	latest, _, _, err := latestControlRunState(ctx, tx, tenantID, run.LegalEntityID, run.FiscalPeriod, run.Subledger, run.BookID)
	if err != nil {
		return err
	}
	latestID := ""
	if latest != nil {
		latestID = latest.ControlRunID
	}
	exc, reperformed, err := controlRunFollowUps(ctx, tx, tenantID, run.ControlRunID)
	if err != nil {
		return err
	}
	return domain.ControlReperformBlock(run, latestID, exc, reperformed)
}

func (s *PgStore) ListControlRuns(ctx context.Context, legalEntityID, fiscalPeriod string) ([]domain.SubledgerControlRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var out []domain.SubledgerControlRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+subledgerControlRunColumns+`
			FROM subledger_control_runs
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND fiscal_period = $3
			ORDER BY run_at DESC
		`, tenantID, legalEntityID, fiscalPeriod)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			run, err := scanSubledgerControlRun(rows)
			if err != nil {
				return err
			}
			out = append(out, *run)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetControlRun fetches one run by id — ACC-06's own GetControlRun query.
func (s *PgStore) GetControlRun(ctx context.Context, controlRunID string) (*domain.SubledgerControlRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var run *domain.SubledgerControlRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		run, err = scanSubledgerControlRun(tx.QueryRow(ctx, `
			SELECT `+subledgerControlRunColumns+`
			FROM subledger_control_runs WHERE tenant_id = $1 AND control_run_id = $2
		`, tenantID, controlRunID))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNoControlRunForScope
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

// GetLatestControlRun answers "what is the most recent finding for this
// control" — the same scope GetCloseBlockingControls and the close-readiness
// check already use (legal entity, subledger, book). An empty fiscalPeriod
// means "any period", which is what the entity-wide blocking-controls read
// needs; a non-empty one narrows to that period's own run.
func (s *PgStore) GetLatestControlRun(ctx context.Context, legalEntityID, fiscalPeriod, subledger, bookID string) (*domain.SubledgerControlRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var run *domain.SubledgerControlRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		run, err = scanSubledgerControlRun(tx.QueryRow(ctx, `
			SELECT `+subledgerControlRunColumns+`
			FROM subledger_control_runs
			WHERE tenant_id = $1 AND legal_entity_id = $2
			  AND ($3 = '' OR fiscal_period = $3) AND subledger = $4
			  AND COALESCE(book_id, '') = $5
			ORDER BY run_at DESC, control_run_id DESC
			LIMIT 1
		`, tenantID, legalEntityID, fiscalPeriod, subledger, bookID))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNoControlRunForScope
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

const controlExceptionColumns = `
	control_exception_id, tenant_id, control_run_id, legal_entity_id, fiscal_period,
	subledger, COALESCE(book_id, ''), status,
	COALESCE(assigned_to_principal_id, ''), assigned_at,
	COALESCE(resolution_note, ''), resolved_at, COALESCE(resolved_by_principal_id, ''), created_at`

func scanControlException(row pgx.Row) (*domain.ControlException, error) {
	var e domain.ControlException
	if err := row.Scan(
		&e.ControlExceptionID, &e.TenantID, &e.ControlRunID, &e.LegalEntityID, &e.FiscalPeriod,
		&e.Subledger, &e.BookID, &e.Status,
		&e.AssignedToPrincipalID, &e.AssignedAt,
		&e.ResolutionNote, &e.ResolvedAt, &e.ResolvedByPrincipalID, &e.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &e, nil
}

func (s *PgStore) GetControlException(ctx context.Context, controlExceptionID string) (*domain.ControlException, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var e *domain.ControlException
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		e, err = scanControlException(tx.QueryRow(ctx, `
			SELECT `+controlExceptionColumns+` FROM control_exceptions
			WHERE tenant_id = $1 AND control_exception_id = $2
		`, tenantID, controlExceptionID))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrControlExceptionNotFound
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}

func (s *PgStore) GetControlExceptionByRun(ctx context.Context, controlRunID string) (*domain.ControlException, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var e *domain.ControlException
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		e, err = scanControlException(tx.QueryRow(ctx, `
			SELECT `+controlExceptionColumns+` FROM control_exceptions
			WHERE tenant_id = $1 AND control_run_id = $2
		`, tenantID, controlRunID))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrControlExceptionNotFound
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}

// AssignException advances OPEN/ASSIGNED -> ASSIGNED, giving the exception a
// real owner — ACC-06's own "no resolution, owner or approval is recorded"
// gap. Reassignable (OPEN or already-ASSIGNED), never from RESOLVED.
func (s *PgStore) AssignException(ctx context.Context, controlExceptionID, assignedToPrincipalID, actorID, correlationID string) (*domain.ControlException, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.ControlException
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		e, err := scanControlException(tx.QueryRow(ctx, `
			SELECT `+controlExceptionColumns+` FROM control_exceptions
			WHERE tenant_id = $1 AND control_exception_id = $2 FOR UPDATE
		`, tenantID, controlExceptionID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrControlExceptionNotFound
		}
		if err != nil {
			return err
		}
		if e.Status == domain.ControlExceptionStatusResolved {
			return domain.ErrControlExceptionNotOpenOrAssigned
		}
		now := time.Now().UTC()
		if _, err := tx.Exec(ctx, `
			UPDATE control_exceptions
			SET status = $1, assigned_to_principal_id = $2, assigned_at = $3
			WHERE tenant_id = $4 AND control_exception_id = $5
		`, domain.ControlExceptionStatusAssigned, assignedToPrincipalID, now, tenantID, controlExceptionID); err != nil {
			return err
		}
		e.Status = domain.ControlExceptionStatusAssigned
		e.AssignedToPrincipalID = assignedToPrincipalID
		e.AssignedAt = &now
		out = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RecordResolution advances OPEN/ASSIGNED -> RESOLVED with a mandatory
// note — the real resolution, owner and approval evidence ACC-06 requires
// instead of "resolved by re-running until it matches."
func (s *PgStore) RecordResolution(ctx context.Context, controlExceptionID, resolutionNote, actorID, correlationID string) (*domain.ControlException, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	// Mandatory evidence, not an optional comment: a resolution without a
	// note is the same unsupported "it's fixed" the old re-run-until-match
	// workflow produced. The handler trims first; this is the store's own
	// guard for every other caller.
	if strings.TrimSpace(resolutionNote) == "" {
		return nil, domain.ErrResolutionNoteRequired
	}
	var out *domain.ControlException
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		e, err := scanControlException(tx.QueryRow(ctx, `
			SELECT `+controlExceptionColumns+` FROM control_exceptions
			WHERE tenant_id = $1 AND control_exception_id = $2 FOR UPDATE
		`, tenantID, controlExceptionID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrControlExceptionNotFound
		}
		if err != nil {
			return err
		}
		if e.Status == domain.ControlExceptionStatusResolved {
			return domain.ErrControlExceptionNotOpenOrAssigned
		}
		now := time.Now().UTC()
		if _, err := tx.Exec(ctx, `
			UPDATE control_exceptions
			SET status = $1, resolution_note = $2, resolved_at = $3, resolved_by_principal_id = $4
			WHERE tenant_id = $5 AND control_exception_id = $6
		`, domain.ControlExceptionStatusResolved, resolutionNote, now, actorID, tenantID, controlExceptionID); err != nil {
			return err
		}
		e.Status = domain.ControlExceptionStatusResolved
		e.ResolutionNote = resolutionNote
		e.ResolvedAt = &now
		e.ResolvedByPrincipalID = actorID
		out = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListOpenExceptions answers ACC-06's own ListOpenExceptions query: every
// OPEN or ASSIGNED exception for a legal entity, newest first.
func (s *PgStore) ListOpenExceptions(ctx context.Context, legalEntityID string) ([]domain.ControlException, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.ControlException
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+controlExceptionColumns+` FROM control_exceptions
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND status IN ($3, $4)
			ORDER BY created_at DESC
		`, tenantID, legalEntityID, domain.ControlExceptionStatusOpen, domain.ControlExceptionStatusAssigned)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanControlException(rows)
			if err != nil {
				return err
			}
			out = append(out, *e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// HasUnresolvedException is ACC-06's own negative-path guard, "Certify with
// unresolved material break," reused by RemoveCloseRequirement: a
// checklist-added SUBLEDGER_CONTROL requirement may not be removed while its
// latest run carries an OPEN or ASSIGNED exception (closing the doc's own
// "a close-adjacent role waiving an unresolved mandatory break" finding).
func (s *PgStore) HasUnresolvedException(ctx context.Context, legalEntityID, subledger, bookID string) (bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	var exists bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// control_exceptions holds tenant_id/legal_entity_id as UUID while
		// subledger_control_runs holds them as VARCHAR (their original
		// shapes). One parameter used against both must be cast explicitly,
		// or Postgres infers UUID for the first use and then refuses
		// "character varying = uuid" in the subquery.
		return tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM control_exceptions ce
				WHERE ce.tenant_id = $1::uuid AND ce.legal_entity_id = $2::uuid AND ce.subledger = $3
				  AND COALESCE(ce.book_id, '') = $4
				  AND ce.status IN ($5, $6)
				  AND ce.control_run_id = (
					SELECT control_run_id FROM subledger_control_runs
					WHERE tenant_id = ($1::uuid)::text AND legal_entity_id = ($2::uuid)::text AND subledger = $3 AND COALESCE(book_id, '') = $4
					ORDER BY run_at DESC, control_run_id DESC LIMIT 1
				  )
			)
		`, tenantID, legalEntityID, subledger, bookID, domain.ControlExceptionStatusOpen, domain.ControlExceptionStatusAssigned).Scan(&exists)
	})
	return exists, err
}

// CertifyControlRun advances a control run to CERTIFIED or FAILED
// (certificationStatus is the caller's choice: CertifyControl passes
// CERTIFIED, RejectControl passes FAILED). Requires no OPEN/ASSIGNED
// exception on this exact run, and maker-checker: principalID must differ
// from who ran it and from who resolved its exception, if any.
func (s *PgStore) CertifyControlRun(ctx context.Context, controlRunID, certificationStatus, note, principalID, actorID, correlationID string) (*domain.SubledgerControlRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.SubledgerControlRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		run, err := scanSubledgerControlRun(tx.QueryRow(ctx, `
			SELECT `+subledgerControlRunColumns+` FROM subledger_control_runs
			WHERE tenant_id = $1 AND control_run_id = $2 FOR UPDATE
		`, tenantID, controlRunID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNoControlRunForScope
		}
		if err != nil {
			return err
		}
		if run.CertificationStatus != nil {
			return domain.ErrControlAlreadyCertified
		}
		// Tracker PC-05a (ZS-FIN-CTO-002 D2): an engine projection is certified or rejected in the engine, never here.
		if run.Engine != nil {
			return domain.ErrControlEngineOwnsLifecycle
		}
		// Tracker PC-04: a reperformed run is superseded by its reperformance, which is what is certified. The reperformance
		// locks this row too, so the two cannot interleave.
		var reperformed, resolvedEarlier bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM subledger_control_runs WHERE tenant_id = $1 AND reperformance_of_run_id = $2)`,
			tenantID, controlRunID).Scan(&reperformed); err != nil {
			return err
		}
		if reperformed {
			return domain.ErrControlAlreadyReperformed
		}
		if run.RunByPrincipalID == principalID {
			return domain.ErrControlSelfCertification
		}
		// Maker-checker across the chain: whoever resolved an exception on a run this one re-performed (directly or further
		// back) explained the break this run proves fixed, so cannot certify it either.
		if err := tx.QueryRow(ctx, `
			WITH RECURSIVE chain(id) AS (
				SELECT reperformance_of_run_id FROM subledger_control_runs WHERE tenant_id = $1 AND control_run_id = $2
				UNION ALL
				SELECT r.reperformance_of_run_id FROM subledger_control_runs r JOIN chain c ON r.control_run_id = c.id WHERE r.tenant_id = $1
			)
			SELECT EXISTS (SELECT 1 FROM control_exceptions e JOIN chain c ON e.control_run_id = c.id
			               WHERE e.tenant_id = $1::uuid AND e.resolved_by_principal_id = $3)
		`, tenantID, controlRunID, principalID).Scan(&resolvedEarlier); err != nil {
			return err
		}
		if resolvedEarlier {
			return domain.ErrControlSelfCertification
		}
		// ZS-FIN-CTO-003 Q15: "Explanation alone is not reperformance." From the approved cut-over an EXCEPTION run is
		// not certified, however well explained: it is reperformed from its frozen evidence, and the reperformance is
		// what is certified. Rejecting it (FAILED) stays possible.
		if run.Status == "EXCEPTION" && certificationStatus == domain.ControlCertificationCertified &&
			!s.exceptionReperformFrom.IsZero() && !run.RunAt.Before(s.exceptionReperformFrom) {
			return domain.ErrControlExceptionNotCertifiable
		}
		if run.Status == "EXCEPTION" {
			exc, eerr := scanControlException(tx.QueryRow(ctx, `
				SELECT `+controlExceptionColumns+` FROM control_exceptions
				WHERE tenant_id = $1 AND control_run_id = $2
			`, tenantID, controlRunID))
			if eerr != nil && !errors.Is(eerr, pgx.ErrNoRows) {
				return eerr
			}
			if exc != nil {
				if exc.Status != domain.ControlExceptionStatusResolved && certificationStatus == domain.ControlCertificationCertified {
					return domain.ErrControlHasUnresolvedException
				}
				if exc.ResolvedByPrincipalID == principalID {
					return domain.ErrControlSelfCertification
				}
			}
		}
		// Tracker PC-05 D3: a run on live totals is a diagnostic. It may be rejected (FAILED), never certified.
		if certificationStatus == domain.ControlCertificationCertified && run.PopulationAssertion != domain.PopulationAsserted {
			return domain.ErrControlPopulationNotAsserted
		}
		now := time.Now().UTC()
		if _, err := tx.Exec(ctx, `
			UPDATE subledger_control_runs
			SET certification_status = $1, certified_at = $2, certified_by_principal_id = $3, certification_note = NULLIF($4, '')
			WHERE tenant_id = $5 AND control_run_id = $6
		`, certificationStatus, now, principalID, note, tenantID, controlRunID); err != nil {
			return err
		}
		fact, legacyType := "control-certified", "control.certified"
		if certificationStatus == domain.ControlCertificationFailed {
			fact, legacyType = "control-failed", "control.failed"
		}
		if err := s.enqueuePeriodEvent(ctx, tx, fact, legacyType, tenantID, run.LegalEntityID, controlRunID, actorID, correlationID, map[string]any{
			"control_run_id":            controlRunID,
			"legal_entity_id":           run.LegalEntityID,
			"fiscal_period":             run.FiscalPeriod,
			"subledger":                 run.Subledger,
			"certification_status":      certificationStatus,
			"certified_by_principal_id": principalID,
			"timestamp":                 now,
		}); err != nil {
			return err
		}
		certStatus := certificationStatus
		run.CertificationStatus = &certStatus
		run.CertifiedAt = &now
		run.CertifiedByPrincipalID = &principalID
		run.CertificationNote = note
		out = run
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

const accrualScheduleColumns = `
	schedule_id, tenant_id, legal_entity_id, description, policy_version,
	total_amount, start_fiscal_period, period_count, debit_account_code,
	credit_account_code, status, created_at, created_by_principal_id,
	submitted_at, submitted_by_principal_id, approved_at, approved_by_principal_id,
	cancelled_at, cancelled_by_principal_id, COALESCE(currency_code, ''), version, schedule_version`

func scanAccrualSchedule(row pgx.Row) (*domain.AccrualSchedule, error) {
	var sch domain.AccrualSchedule
	if err := row.Scan(
		&sch.ScheduleID, &sch.TenantID, &sch.LegalEntityID, &sch.Description, &sch.PolicyVersion,
		&sch.TotalAmount, &sch.StartFiscalPeriod, &sch.PeriodCount, &sch.DebitAccountCode,
		&sch.CreditAccountCode, &sch.Status, &sch.CreatedAt, &sch.CreatedByPrincipalID,
		&sch.SubmittedAt, &sch.SubmittedByPrincipalID, &sch.ApprovedAt, &sch.ApprovedByPrincipalID,
		&sch.CancelledAt, &sch.CancelledByPrincipalID, &sch.CurrencyCode, &sch.Version, &sch.ScheduleVersion,
	); err != nil {
		return nil, err
	}
	return &sch, nil
}

// CreateAccrualSchedule persists a new ACC-07 schedule in DRAFT status and
// claims idempotencyKey for it (see createWithClaim). On a replay *sch is
// overwritten with the schedule the key originally created, as it now stands,
// and replay is true.
func (s *PgStore) CreateAccrualSchedule(ctx context.Context, sch *domain.AccrualSchedule, idempotencyKey, requestHash string) (replay bool, err error) {
	return s.createWithClaim(ctx, idempotencyKey, CommandCreateAccrual, requestHash, targetAccrualSchedule, sch.ScheduleID,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO accrual_schedules (
					schedule_id, tenant_id, legal_entity_id, description, policy_version,
					total_amount, start_fiscal_period, period_count, debit_account_code,
					credit_account_code, status, created_at, created_by_principal_id, currency_code
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NULLIF($14, ''))
			`, sch.ScheduleID, svcmiddleware.TenantFromContext(ctx), sch.LegalEntityID, sch.Description, sch.PolicyVersion,
				sch.TotalAmount, sch.StartFiscalPeriod, sch.PeriodCount, sch.DebitAccountCode,
				sch.CreditAccountCode, sch.Status, sch.CreatedAt, sch.CreatedByPrincipalID, sch.CurrencyCode)
			if err != nil {
				return err
			}
			sch.Version = 1 // the row was just inserted at version 1 (migration 000032)
			tenantID := svcmiddleware.TenantFromContext(ctx)
			legalEntityID, total, currency, err := accrualScheduleFacts(ctx, tx, tenantID, sch.ScheduleID)
			if err != nil {
				return err
			}
			return s.enqueueAccrualEvent(ctx, tx, "created", tenantID, legalEntityID, sch.ScheduleID, sch.CreatedByPrincipalID, map[string]any{
				"schedule_id":             sch.ScheduleID,
				"legal_entity_id":         legalEntityID,
				"description":             sch.Description,
				"policy_version":          sch.PolicyVersion,
				"total_amount":            total,
				"currency_code":           currency,
				"start_fiscal_period":     sch.StartFiscalPeriod,
				"period_count":            sch.PeriodCount,
				"debit_account_code":      sch.DebitAccountCode,
				"credit_account_code":     sch.CreditAccountCode,
				"status":                  sch.Status,
				"created_by_principal_id": sch.CreatedByPrincipalID,
				"created_at":              sch.CreatedAt,
			})
		},
		func(tx pgx.Tx, id string) error {
			existing, err := scanAccrualSchedule(tx.QueryRow(ctx, `SELECT `+accrualScheduleColumns+` FROM accrual_schedules WHERE tenant_id = $2 AND schedule_id = $1`, id, tenantOf(ctx)))
			if err != nil {
				return err
			}
			*sch = *existing
			return nil
		})
}

func (s *PgStore) GetAccrualSchedule(ctx context.Context, scheduleID string) (*domain.AccrualSchedule, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var sch *domain.AccrualSchedule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+accrualScheduleColumns+` FROM accrual_schedules WHERE tenant_id = $2 AND schedule_id = $1`, scheduleID, tenantOf(ctx))
		var err error
		sch, err = scanAccrualSchedule(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAccrualNotFound
		}
		return mapPgError(err)
	})
	if err != nil {
		return nil, err
	}
	return sch, nil
}

func (s *PgStore) ListAccrualSchedules(ctx context.Context, legalEntityID string) ([]domain.AccrualSchedule, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.AccrualSchedule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+accrualScheduleColumns+` FROM accrual_schedules WHERE tenant_id = $1 AND legal_entity_id = $2 ORDER BY created_at DESC`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			sch, err := scanAccrualSchedule(rows)
			if err != nil {
				return err
			}
			out = append(out, *sch)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// transitionArgs orders the parameters of a guarded status UPDATE: $1 the
// row's id, $2 the status it must be in, $3 the status it moves to, and $4
// onward the setClause's own values — the numbering every setClause in this
// file is written against.
//
// These were appended as (toStatus, setClause values..., id, fromStatus)
// while the SQL read the id from $2 and the from-status from $3, so any
// transition with a setClause compared the id to a timestamp or principal
// and failed with SQLSTATE 22P02 (surfacing as "fiscal period not found").
// Every ACC-07 submit/approve/cancel, ACC-08 approve/terminate and ACC-17
// validate/approve/post/reconcile/certify/quarantine failed against a real
// database; only stub-store tests ever exercised them.
func transitionArgs(id, fromStatus, toStatus string, setArgs []any) []any {
	return append([]any{id, fromStatus, toStatus}, setArgs...)
}

// transitionAccrualStatusTx is transitionAccrualStatus's body, taking an
// already-open transaction so a claim-protected caller (SubmitAccrualSchedule,
// ApproveAccrualSchedule, CancelAccrualSchedule) can run the guarded UPDATE
// and the command_idempotency claim in one transaction.
func (s *PgStore) transitionAccrualStatusTx(ctx context.Context, tx pgx.Tx, scheduleID, fromStatus, toStatus, setClause string, args ...any) error {
	targs := append(transitionArgs(scheduleID, fromStatus, toStatus, args), tenantOf(ctx))
	query := fmt.Sprintf(`UPDATE accrual_schedules SET status = $3%s WHERE tenant_id = $%d AND schedule_id = $1 AND status = $2`, setClause, len(targs))
	tag, err := tx.Exec(ctx, query, targs...)
	if err != nil {
		return mapPgError(err)
	}
	if tag.RowsAffected() == 0 {
		// Either the schedule does not exist, or it exists but is not in
		// fromStatus. Distinguished so the handler can tell "not found"
		// from "wrong state" rather than reporting both the same way.
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM accrual_schedules WHERE tenant_id = $2 AND schedule_id = $1)`, scheduleID, tenantOf(ctx)).Scan(&exists); err != nil {
			return mapPgError(err)
		}
		if !exists {
			return domain.ErrAccrualNotFound
		}
		return domain.ErrInvalidAccrualTransition
	}
	return nil
}

// transitionAccrualStatus moves a schedule from fromStatus to toStatus,
// atomically guarded by a WHERE status = fromStatus clause — the same
// posture as LockFiscalPeriod's OPEN-only guard. setClause supplies any
// additional columns (timestamps/actor) the specific transition sets. Used
// by the internal, non-claim-protected transitions (Activate, Complete).
func (s *PgStore) transitionAccrualStatus(ctx context.Context, scheduleID, fromStatus, toStatus, setClause string, args ...any) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return s.transitionAccrualStatusTx(ctx, tx, scheduleID, fromStatus, toStatus, setClause, args...)
	})
}

// loadAccrualSchedule is the transitionWithClaim load callback shared by
// Submit/Approve/Cancel/Amend: on a replay, *sch is overwritten with the
// schedule as it now stands, the same contract CreateAccrualSchedule gives.
func loadAccrualSchedule(ctx context.Context, tx pgx.Tx, sch *domain.AccrualSchedule, id string) error {
	existing, err := scanAccrualSchedule(tx.QueryRow(ctx, `SELECT `+accrualScheduleColumns+` FROM accrual_schedules WHERE tenant_id = $2 AND schedule_id = $1`, id, tenantOf(ctx)))
	if err != nil {
		return err
	}
	*sch = *existing
	return nil
}

// SubmitAccrualSchedule moves sch from DRAFT to PENDING_APPROVAL, claiming
// idempotencyKey in the same transaction (SPEC_DEVIATIONS A11: a retry after
// a lost response previously got 422 instead of the schedule it already
// submitted). On replay=true, *sch holds the schedule as it now stands —
// which may be past PENDING_APPROVAL if it was since approved.
func (s *PgStore) SubmitAccrualSchedule(ctx context.Context, sch *domain.AccrualSchedule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error) {
	return s.transitionWithClaim(ctx, idempotencyKey, CommandSubmitAccrual, requestHash, targetAccrualSchedule, sch.ScheduleID,
		func(tx pgx.Tx) error {
			return s.transitionAccrualStatusTx(ctx, tx, sch.ScheduleID, domain.AccrualStatusDraft, domain.AccrualStatusPendingApproval,
				`, submitted_at = $4, submitted_by_principal_id = $5`, at, principalID)
		},
		func(tx pgx.Tx, id string) error { return loadAccrualSchedule(ctx, tx, sch, id) })
}

// ApproveAccrualSchedule moves sch from PENDING_APPROVAL to APPROVED, claiming
// idempotencyKey in the same transaction (SPEC_DEVIATIONS A11).
func (s *PgStore) ApproveAccrualSchedule(ctx context.Context, sch *domain.AccrualSchedule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error) {
	return s.transitionWithClaim(ctx, idempotencyKey, CommandApproveAccrual, requestHash, targetAccrualSchedule, sch.ScheduleID,
		func(tx pgx.Tx) error {
			if err := s.transitionAccrualStatusTx(ctx, tx, sch.ScheduleID, domain.AccrualStatusPendingApproval, domain.AccrualStatusApproved,
				`, approved_at = $4, approved_by_principal_id = $5`, at, principalID); err != nil {
				return err
			}
			tenantID := svcmiddleware.TenantFromContext(ctx)
			legalEntityID, total, currency, err := accrualScheduleFacts(ctx, tx, tenantID, sch.ScheduleID)
			if err != nil {
				return err
			}
			return s.enqueueAccrualEvent(ctx, tx, "approved", tenantID, legalEntityID, sch.ScheduleID, principalID, map[string]any{
				"schedule_id":              sch.ScheduleID,
				"legal_entity_id":          legalEntityID,
				"total_amount":             total,
				"currency_code":            currency,
				"approved_by_principal_id": principalID,
				"approved_at":              at,
			})
		},
		func(tx pgx.Tx, id string) error { return loadAccrualSchedule(ctx, tx, sch, id) })
}

// ActivateAccrualSchedule moves APPROVED -> ACTIVE, on the first
// recognition run. A no-op (not an error) if the schedule is already
// ACTIVE — the caller here is the recognition path itself, which must stay
// idempotent on replay.
func (s *PgStore) ActivateAccrualSchedule(ctx context.Context, scheduleID string) error {
	err := s.transitionAccrualStatus(ctx, scheduleID, domain.AccrualStatusApproved, domain.AccrualStatusActive, "")
	if errors.Is(err, domain.ErrInvalidAccrualTransition) {
		return nil
	}
	return err
}

func (s *PgStore) CompleteAccrualSchedule(ctx context.Context, scheduleID string) error {
	return s.transitionAccrualStatus(ctx, scheduleID, domain.AccrualStatusActive, domain.AccrualStatusCompleted, "")
}

// CancelAccrualSchedule moves sch from fromStatus to CANCELLED, claiming
// idempotencyKey in the same transaction (SPEC_DEVIATIONS A11).
// CancelAccrualSchedule moves sch to CANCELLED from any status except
// COMPLETED or CANCELLED, claiming idempotencyKey in the same transaction
// (SPEC_DEVIATIONS A11).
//
// The guard is a fixed disallowed set, not "= fromStatus": fromStatus is the
// schedule's status at GET time, so on an already-committed replay it would
// already read CANCELLED, and a WHERE on that value would let the call
// cancel a CANCELLED row a second time, or (on a stale fromStatus from a
// racing request) a COMPLETED one. transitionWithClaim's own claim lookup
// runs first, so a genuine retry under the same key never reaches this
// guard at all — it replays from the claim instead.
func (s *PgStore) CancelAccrualSchedule(ctx context.Context, sch *domain.AccrualSchedule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error) {
	return s.transitionWithClaim(ctx, idempotencyKey, CommandCancelAccrual, requestHash, targetAccrualSchedule, sch.ScheduleID,
		func(tx pgx.Tx) error {
			if err := checkExpectedVersion(ctx, tx, "accrual_schedules", sch.ScheduleID); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
				UPDATE accrual_schedules SET status = $2, cancelled_at = $3, cancelled_by_principal_id = $4
				WHERE tenant_id = $7 AND schedule_id = $1 AND status NOT IN ($5, $6)
			`, sch.ScheduleID, domain.AccrualStatusCancelled, at, principalID,
				domain.AccrualStatusCompleted, domain.AccrualStatusCancelled, tenantOf(ctx))
			if err != nil {
				return mapPgError(err)
			}
			if tag.RowsAffected() == 0 {
				var exists bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM accrual_schedules WHERE tenant_id = $2 AND schedule_id = $1)`, sch.ScheduleID, tenantOf(ctx)).Scan(&exists); err != nil {
					return mapPgError(err)
				}
				if !exists {
					return domain.ErrAccrualNotFound
				}
				return domain.ErrInvalidAccrualTransition
			}
			return nil
		},
		func(tx pgx.Tx, id string) error { return loadAccrualSchedule(ctx, tx, sch, id) })
}

// AmendAccrualSchedule updates the FUTURE shape of an APPROVED/ACTIVE
// schedule, claiming idempotencyKey in the same transaction (SPEC_DEVIATIONS
// A11). Callers must have already verified periodCount does not drop below
// the number of periods already recognized (ErrAmendWouldDropRecognizedPeriods)
// — enforced by the handler, not here, since only the handler has counted
// recognition instances.
const recognitionInstanceColumns = `
	recognition_instance_id, tenant_id, schedule_id, fiscal_period,
	recognized_amount, journal_id, recognized_at, recognized_by_principal_id, schedule_version`

func scanRecognitionInstance(row pgx.Row) (*domain.RecognitionInstance, error) {
	var inst domain.RecognitionInstance
	if err := row.Scan(
		&inst.RecognitionInstanceID, &inst.TenantID, &inst.ScheduleID, &inst.FiscalPeriod,
		&inst.RecognizedAmount, &inst.JournalID, &inst.RecognizedAt, &inst.RecognizedByPrincipalID, &inst.ScheduleVersion,
	); err != nil {
		return nil, err
	}
	return &inst, nil
}

// CreateRecognitionInstance inserts a permanent recognition record.
// Idempotent on the UNIQUE(schedule_id, fiscal_period) constraint: a
// replayed recognition run for a period already recognized returns
// created=false and the EXISTING instance rather than erroring — the
// spec's own negative-path requirement that a replay produce "no
// unauthorized or duplicate accounting consequence."
func (s *PgStore) CreateRecognitionInstance(ctx context.Context, inst *domain.RecognitionInstance) (created bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		current, err := lockScheduleForRecognition(ctx, tx, "accrual_schedules", tenantID, inst.ScheduleID)
		if err != nil {
			return err
		}
		s.warnSupersededRecognition("accrual", inst.ScheduleID, inst.FiscalPeriod, inst.ScheduleVersion, current)
		tag, err := tx.Exec(ctx, `
			INSERT INTO accrual_recognition_instances (
				recognition_instance_id, tenant_id, schedule_id, fiscal_period,
				recognized_amount, journal_id, recognized_at, recognized_by_principal_id, schedule_version
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (schedule_id, fiscal_period) DO NOTHING
		`, inst.RecognitionInstanceID, tenantID, inst.ScheduleID, inst.FiscalPeriod,
			inst.RecognizedAmount, inst.JournalID, inst.RecognizedAt, inst.RecognizedByPrincipalID, recognitionScheduleVersion(inst.ScheduleVersion, current))
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			created = false
			row := tx.QueryRow(ctx, `SELECT `+recognitionInstanceColumns+` FROM accrual_recognition_instances WHERE tenant_id = $3 AND schedule_id = $1 AND fiscal_period = $2`, inst.ScheduleID, inst.FiscalPeriod, tenantOf(ctx))
			existing, err := scanRecognitionInstance(row)
			if err != nil {
				return err
			}
			*inst = *existing
			return nil
		}
		created = true
		// Only a recognition this call recorded is a new fact; a replayed period above publishes nothing.
		legalEntityID, _, currency, err := accrualScheduleFacts(ctx, tx, tenantID, inst.ScheduleID)
		if err != nil {
			return err
		}
		var amount string
		if err := tx.QueryRow(ctx, `SELECT recognized_amount::text FROM accrual_recognition_instances WHERE tenant_id = $1 AND recognition_instance_id = $2`,
			tenantID, inst.RecognitionInstanceID).Scan(&amount); err != nil {
			return err
		}
		return s.enqueueAccrualEvent(ctx, tx, "recognized", tenantID, legalEntityID, inst.ScheduleID, inst.RecognizedByPrincipalID, map[string]any{
			"recognition_instance_id":    inst.RecognitionInstanceID,
			"schedule_id":                inst.ScheduleID,
			"legal_entity_id":            legalEntityID,
			"fiscal_period":              inst.FiscalPeriod,
			"recognized_amount":          amount,
			"currency_code":              currency,
			"journal_id":                 inst.JournalID,
			"recognized_at":              inst.RecognizedAt,
			"recognized_by_principal_id": inst.RecognizedByPrincipalID,
		})
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

// GetRecognitionInstanceByPeriod is ReverseAccrualRecognition's own lookup
// — it must reverse a specific, already-recognized period, not "whichever
// instance happens to be latest."
func (s *PgStore) GetRecognitionInstanceByPeriod(ctx context.Context, scheduleID, fiscalPeriod string) (*domain.RecognitionInstance, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var inst *domain.RecognitionInstance
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+recognitionInstanceColumns+` FROM accrual_recognition_instances WHERE tenant_id = $3 AND schedule_id = $1 AND fiscal_period = $2`, scheduleID, fiscalPeriod, tenantOf(ctx))
		var err error
		inst, err = scanRecognitionInstance(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrRecognitionInstanceNotFound
		}
		return mapPgError(err)
	})
	if err != nil {
		return nil, err
	}
	return inst, nil
}

const recognitionReversalColumns = `
	recognition_reversal_id, tenant_id, schedule_id, recognition_instance_id,
	reversing_journal_id, reason, reversed_at, reversed_by_principal_id`

func scanRecognitionReversal(row pgx.Row) (*domain.RecognitionReversal, error) {
	var rev domain.RecognitionReversal
	if err := row.Scan(
		&rev.RecognitionReversalID, &rev.TenantID, &rev.ScheduleID, &rev.RecognitionInstanceID,
		&rev.ReversingJournalID, &rev.Reason, &rev.ReversedAt, &rev.ReversedByPrincipalID,
	); err != nil {
		return nil, err
	}
	return &rev, nil
}

// GetRecognitionReversalByInstance answers "has this recognition already
// been reversed" — checked BEFORE calling general-ledger-svc, so a
// replayed reverse request never even attempts a second GL reversal call.
func (s *PgStore) GetRecognitionReversalByInstance(ctx context.Context, recognitionInstanceID string) (*domain.RecognitionReversal, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var rev *domain.RecognitionReversal
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+recognitionReversalColumns+` FROM accrual_recognition_reversals WHERE tenant_id = $2 AND recognition_instance_id = $1`, recognitionInstanceID, tenantOf(ctx))
		var err error
		rev, err = scanRecognitionReversal(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // not found is not an error here — caller checks rev == nil
		}
		return mapPgError(err)
	})
	if err != nil {
		return nil, err
	}
	return rev, nil
}

// CreateRecognitionReversal inserts a permanent reversal record. Idempotent
// on the UNIQUE(recognition_instance_id) constraint (migration 000012): a
// replayed reverse call — including a race between two concurrent callers
// — returns created=false and the EXISTING reversal rather than a second
// row, closing the spec's own "Auto-reversal duplicates" negative path at
// the database level, not just via the handler's own pre-check.
func (s *PgStore) CreateRecognitionReversal(ctx context.Context, rev *domain.RecognitionReversal) (created bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, txErr := tx.Exec(ctx, `
			INSERT INTO accrual_recognition_reversals (
				recognition_reversal_id, tenant_id, schedule_id, recognition_instance_id,
				reversing_journal_id, reason, reversed_at, reversed_by_principal_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (recognition_instance_id) DO NOTHING
		`, rev.RecognitionReversalID, tenantID, rev.ScheduleID, rev.RecognitionInstanceID,
			rev.ReversingJournalID, rev.Reason, rev.ReversedAt, rev.ReversedByPrincipalID)
		if txErr != nil {
			return mapPgError(txErr)
		}
		if tag.RowsAffected() == 0 {
			created = false
			row := tx.QueryRow(ctx, `SELECT `+recognitionReversalColumns+` FROM accrual_recognition_reversals WHERE tenant_id = $2 AND recognition_instance_id = $1`, rev.RecognitionInstanceID, tenantOf(ctx))
			existing, scanErr := scanRecognitionReversal(row)
			if scanErr != nil {
				return scanErr
			}
			*rev = *existing
			return nil
		}
		created = true
		// Only a reversal this call recorded is a new fact; a replayed one above publishes nothing.
		legalEntityID, _, currency, err := accrualScheduleFacts(ctx, tx, tenantID, rev.ScheduleID)
		if err != nil {
			return err
		}
		var period, amount string
		if err := tx.QueryRow(ctx, `
			SELECT fiscal_period, recognized_amount::text FROM accrual_recognition_instances
			 WHERE tenant_id = $1 AND recognition_instance_id = $2`, tenantID, rev.RecognitionInstanceID).Scan(&period, &amount); err != nil {
			return err
		}
		return s.enqueueAccrualEvent(ctx, tx, "reversed", tenantID, legalEntityID, rev.ScheduleID, rev.ReversedByPrincipalID, map[string]any{
			"recognition_reversal_id":  rev.RecognitionReversalID,
			"recognition_instance_id":  rev.RecognitionInstanceID,
			"schedule_id":              rev.ScheduleID,
			"legal_entity_id":          legalEntityID,
			"fiscal_period":            period,
			"reversed_amount":          amount,
			"currency_code":            currency,
			"reversing_journal_id":     rev.ReversingJournalID,
			"reason":                   rev.Reason,
			"reversed_at":              rev.ReversedAt,
			"reversed_by_principal_id": rev.ReversedByPrincipalID,
		})
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

func (s *PgStore) ListRecognitionInstances(ctx context.Context, scheduleID string) ([]domain.RecognitionInstance, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.RecognitionInstance
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+recognitionInstanceColumns+` FROM accrual_recognition_instances WHERE tenant_id = $2 AND schedule_id = $1 ORDER BY fiscal_period ASC`, scheduleID, tenantOf(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			inst, err := scanRecognitionInstance(rows)
			if err != nil {
				return err
			}
			out = append(out, *inst)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

const prepaymentScheduleColumns = `
	schedule_id, tenant_id, legal_entity_id, description,
	total_amount, start_fiscal_period, period_count, debit_account_code,
	credit_account_code, status, created_at, created_by_principal_id,
	approved_at, approved_by_principal_id,
	terminated_at, terminated_by_principal_id, termination_reason, termination_final_treatment,
	COALESCE(currency_code, ''), version, schedule_version`

func scanPrepaymentSchedule(row pgx.Row) (*domain.PrepaymentSchedule, error) {
	var sch domain.PrepaymentSchedule
	if err := row.Scan(
		&sch.ScheduleID, &sch.TenantID, &sch.LegalEntityID, &sch.Description,
		&sch.TotalAmount, &sch.StartFiscalPeriod, &sch.PeriodCount, &sch.DebitAccountCode,
		&sch.CreditAccountCode, &sch.Status, &sch.CreatedAt, &sch.CreatedByPrincipalID,
		&sch.ApprovedAt, &sch.ApprovedByPrincipalID,
		&sch.TerminatedAt, &sch.TerminatedByPrincipalID, &sch.TerminationReason, &sch.TerminationFinalTreatment,
		&sch.CurrencyCode, &sch.Version, &sch.ScheduleVersion,
	); err != nil {
		return nil, err
	}
	return &sch, nil
}

// CreatePrepaymentSchedule persists a new ACC-08 schedule in DRAFT status and
// claims idempotencyKey for it, exactly as CreateAccrualSchedule.
func (s *PgStore) CreatePrepaymentSchedule(ctx context.Context, sch *domain.PrepaymentSchedule, idempotencyKey, requestHash string) (replay bool, err error) {
	return s.createWithClaim(ctx, idempotencyKey, CommandCreatePrepayment, requestHash, targetPrepaymentSchedule, sch.ScheduleID,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO prepayment_schedules (
					schedule_id, tenant_id, legal_entity_id, description,
					total_amount, start_fiscal_period, period_count, debit_account_code,
					credit_account_code, status, created_at, created_by_principal_id, currency_code
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NULLIF($13, ''))
			`, sch.ScheduleID, svcmiddleware.TenantFromContext(ctx), sch.LegalEntityID, sch.Description,
				sch.TotalAmount, sch.StartFiscalPeriod, sch.PeriodCount, sch.DebitAccountCode,
				sch.CreditAccountCode, sch.Status, sch.CreatedAt, sch.CreatedByPrincipalID, sch.CurrencyCode)
			if err != nil {
				return err
			}
			sch.Version = 1 // the row was just inserted at version 1 (migration 000032)
			tenantID := svcmiddleware.TenantFromContext(ctx)
			f, err := prepaymentScheduleFacts(ctx, tx, tenantID, sch.ScheduleID)
			if err != nil {
				return err
			}
			return s.enqueuePrepaymentEvent(ctx, tx, "created", tenantID, f.legalEntityID, sch.ScheduleID, sch.CreatedByPrincipalID, map[string]any{
				"schedule_id":             sch.ScheduleID,
				"legal_entity_id":         f.legalEntityID,
				"description":             sch.Description,
				"total_amount":            f.total,
				"currency_code":           f.currency,
				"start_fiscal_period":     sch.StartFiscalPeriod,
				"period_count":            f.periodCount,
				"debit_account_code":      sch.DebitAccountCode,
				"credit_account_code":     sch.CreditAccountCode,
				"status":                  sch.Status,
				"version":                 f.version,
				"created_by_principal_id": sch.CreatedByPrincipalID,
				"created_at":              sch.CreatedAt,
			})
		},
		func(tx pgx.Tx, id string) error {
			existing, err := scanPrepaymentSchedule(tx.QueryRow(ctx, `SELECT `+prepaymentScheduleColumns+` FROM prepayment_schedules WHERE tenant_id = $2 AND schedule_id = $1`, id, tenantOf(ctx)))
			if err != nil {
				return err
			}
			*sch = *existing
			return nil
		})
}

func (s *PgStore) GetPrepaymentSchedule(ctx context.Context, scheduleID string) (*domain.PrepaymentSchedule, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var sch *domain.PrepaymentSchedule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+prepaymentScheduleColumns+` FROM prepayment_schedules WHERE tenant_id = $2 AND schedule_id = $1`, scheduleID, tenantOf(ctx))
		var err error
		sch, err = scanPrepaymentSchedule(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrPrepaymentNotFound
		}
		return mapPgError(err)
	})
	if err != nil {
		return nil, err
	}
	return sch, nil
}

func (s *PgStore) ListPrepaymentSchedules(ctx context.Context, legalEntityID string) ([]domain.PrepaymentSchedule, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.PrepaymentSchedule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+prepaymentScheduleColumns+` FROM prepayment_schedules WHERE tenant_id = $1 AND legal_entity_id = $2 ORDER BY created_at DESC`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			sch, err := scanPrepaymentSchedule(rows)
			if err != nil {
				return err
			}
			out = append(out, *sch)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// transitionPrepaymentStatusTx is transitionPrepaymentStatus's body, taking
// an already-open transaction so a claim-protected caller
// (ApprovePrepaymentSchedule) can run the guarded UPDATE and the
// command_idempotency claim in one transaction.
func (s *PgStore) transitionPrepaymentStatusTx(ctx context.Context, tx pgx.Tx, scheduleID, fromStatus, toStatus, setClause string, args ...any) error {
	targs := append(transitionArgs(scheduleID, fromStatus, toStatus, args), tenantOf(ctx))
	query := fmt.Sprintf(`UPDATE prepayment_schedules SET status = $3%s WHERE tenant_id = $%d AND schedule_id = $1 AND status = $2`, setClause, len(targs))
	tag, err := tx.Exec(ctx, query, targs...)
	if err != nil {
		return mapPgError(err)
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM prepayment_schedules WHERE tenant_id = $2 AND schedule_id = $1)`, scheduleID, tenantOf(ctx)).Scan(&exists); err != nil {
			return mapPgError(err)
		}
		if !exists {
			return domain.ErrPrepaymentNotFound
		}
		return domain.ErrInvalidPrepaymentTransition
	}
	return nil
}

// transitionPrepaymentStatus is used by the internal, non-claim-protected
// transitions (Activate, Complete).
func (s *PgStore) transitionPrepaymentStatus(ctx context.Context, scheduleID, fromStatus, toStatus, setClause string, args ...any) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return s.transitionPrepaymentStatusTx(ctx, tx, scheduleID, fromStatus, toStatus, setClause, args...)
	})
}

// loadPrepaymentSchedule is the transitionWithClaim load callback shared by
// Approve/Modify/Terminate: on a replay, *sch is overwritten with the
// schedule as it now stands, the same contract CreatePrepaymentSchedule gives.
func loadPrepaymentSchedule(ctx context.Context, tx pgx.Tx, sch *domain.PrepaymentSchedule, id string) error {
	existing, err := scanPrepaymentSchedule(tx.QueryRow(ctx, `SELECT `+prepaymentScheduleColumns+` FROM prepayment_schedules WHERE tenant_id = $2 AND schedule_id = $1`, id, tenantOf(ctx)))
	if err != nil {
		return err
	}
	*sch = *existing
	return nil
}

// ApprovePrepaymentSchedule moves sch from DRAFT to APPROVED, claiming
// idempotencyKey in the same transaction (SPEC_DEVIATIONS A11).
func (s *PgStore) ApprovePrepaymentSchedule(ctx context.Context, sch *domain.PrepaymentSchedule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error) {
	return s.transitionWithClaim(ctx, idempotencyKey, CommandApprovePrepayment, requestHash, targetPrepaymentSchedule, sch.ScheduleID,
		func(tx pgx.Tx) error {
			return s.transitionPrepaymentStatusTx(ctx, tx, sch.ScheduleID, domain.PrepaymentStatusDraft, domain.PrepaymentStatusApproved,
				`, approved_at = $4, approved_by_principal_id = $5`, at, principalID)
		},
		func(tx pgx.Tx, id string) error { return loadPrepaymentSchedule(ctx, tx, sch, id) })
}

// ActivatePrepaymentSchedule moves APPROVED -> ACTIVE on the first
// recognition run — a no-op (not an error) if already ACTIVE, same
// idempotent-on-replay posture as ACC-07's ActivateAccrualSchedule.
func (s *PgStore) ActivatePrepaymentSchedule(ctx context.Context, scheduleID string) error {
	err := s.transitionPrepaymentStatus(ctx, scheduleID, domain.PrepaymentStatusApproved, domain.PrepaymentStatusActive, "")
	if errors.Is(err, domain.ErrInvalidPrepaymentTransition) {
		return nil
	}
	return err
}

// CompletePrepaymentSchedule moves ACTIVE -> COMPLETED once every period is recognized, and publishes
// prepayment-schedule.completed in the same transaction. principalID is whoever ran the final recognition. The guarded
// UPDATE is what makes the event once-only: a second call finds the schedule COMPLETED and writes nothing.
func (s *PgStore) CompletePrepaymentSchedule(ctx context.Context, scheduleID, principalID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if err := s.transitionPrepaymentStatusTx(ctx, tx, scheduleID, domain.PrepaymentStatusActive, domain.PrepaymentStatusCompleted, ""); err != nil {
			return err
		}
		f, err := prepaymentScheduleFacts(ctx, tx, tenantID, scheduleID)
		if err != nil {
			return err
		}
		return s.enqueuePrepaymentEvent(ctx, tx, "completed", tenantID, f.legalEntityID, scheduleID, principalID, map[string]any{
			"schedule_id":               scheduleID,
			"legal_entity_id":           f.legalEntityID,
			"total_amount":              f.total,
			"recognized_total":          f.recognized,
			"remaining_balance":         f.remaining,
			"currency_code":             f.currency,
			"period_count":              f.periodCount,
			"version":                   f.version,
			"completed_by_principal_id": principalID,
			"completed_at":              time.Now().UTC(),
		})
	})
}

// TerminatePrepaymentSchedule moves sch to TERMINATED from any status except
// COMPLETED or TERMINATED, claiming idempotencyKey in the same transaction
// (SPEC_DEVIATIONS A11).
//
// The guard is a fixed disallowed set, not "= fromStatus" — see
// CancelAccrualSchedule's doc comment for why a caller-supplied fromStatus
// (the schedule's status at GET time) is unsafe as the sole guard: on an
// already-committed replay it would read TERMINATED, and comparing against
// that value would let the UPDATE re-terminate (or, on a stale read, wrongly
// terminate a COMPLETED schedule).
func (s *PgStore) TerminatePrepaymentSchedule(ctx context.Context, sch *domain.PrepaymentSchedule, principalID, reason, treatment, idempotencyKey, requestHash string, at time.Time) (replay bool, err error) {
	return s.transitionWithClaim(ctx, idempotencyKey, CommandTerminatePrepayment, requestHash, targetPrepaymentSchedule, sch.ScheduleID,
		func(tx pgx.Tx) error {
			if err := checkExpectedVersion(ctx, tx, "prepayment_schedules", sch.ScheduleID); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
				UPDATE prepayment_schedules
				SET status = $2, terminated_at = $3, terminated_by_principal_id = $4,
				    termination_reason = $5, termination_final_treatment = $6
				WHERE tenant_id = $9 AND schedule_id = $1 AND status NOT IN ($7, $8)
			`, sch.ScheduleID, domain.PrepaymentStatusTerminated, at, principalID, reason, treatment,
				domain.PrepaymentStatusCompleted, domain.PrepaymentStatusTerminated, tenantOf(ctx))
			if err != nil {
				return mapPgError(err)
			}
			if tag.RowsAffected() == 0 {
				var exists bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM prepayment_schedules WHERE tenant_id = $2 AND schedule_id = $1)`, sch.ScheduleID, tenantOf(ctx)).Scan(&exists); err != nil {
					return mapPgError(err)
				}
				if !exists {
					return domain.ErrPrepaymentNotFound
				}
				return domain.ErrInvalidPrepaymentTransition
			}
			// remaining_balance is what the schedule leaves unrecognized: the amount written off under WRITE_OFF, and
			// zero under RECOGNIZE_REMAINING once its settlement is recorded.
			tenantID := tenantOf(ctx)
			f, err := prepaymentScheduleFacts(ctx, tx, tenantID, sch.ScheduleID)
			if err != nil {
				return err
			}
			return s.enqueuePrepaymentEvent(ctx, tx, "terminated", tenantID, f.legalEntityID, sch.ScheduleID, principalID, map[string]any{
				"schedule_id":                sch.ScheduleID,
				"legal_entity_id":            f.legalEntityID,
				"reason":                     reason,
				"final_balance_treatment":    treatment,
				"total_amount":               f.total,
				"recognized_total":           f.recognized,
				"remaining_balance":          f.remaining,
				"currency_code":              f.currency,
				"version":                    f.version,
				"terminated_by_principal_id": principalID,
				"terminated_at":              at,
			})
		},
		func(tx pgx.Tx, id string) error { return loadPrepaymentSchedule(ctx, tx, sch, id) })
}

const prepaymentRecognitionColumns = `
	recognition_instance_id, tenant_id, schedule_id, fiscal_period,
	recognized_amount, journal_id, recognized_at, recognized_by_principal_id, schedule_version`

func scanPrepaymentRecognition(row pgx.Row) (*domain.PrepaymentRecognitionInstance, error) {
	var inst domain.PrepaymentRecognitionInstance
	if err := row.Scan(
		&inst.RecognitionInstanceID, &inst.TenantID, &inst.ScheduleID, &inst.FiscalPeriod,
		&inst.RecognizedAmount, &inst.JournalID, &inst.RecognizedAt, &inst.RecognizedByPrincipalID, &inst.ScheduleVersion,
	); err != nil {
		return nil, err
	}
	return &inst, nil
}

// CreatePrepaymentRecognition mirrors ACC-07's CreateRecognitionInstance:
// idempotent on the UNIQUE(schedule_id, fiscal_period) constraint — a
// replayed recognition (or a replayed terminate, via the pseudo-period
// TerminationPseudoPeriod) returns the EXISTING instance rather than
// erroring or duplicating.
func (s *PgStore) CreatePrepaymentRecognition(ctx context.Context, inst *domain.PrepaymentRecognitionInstance) (created bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		current, err := lockScheduleForRecognition(ctx, tx, "prepayment_schedules", tenantID, inst.ScheduleID)
		if err != nil {
			return err
		}
		s.warnSupersededRecognition("prepayment", inst.ScheduleID, inst.FiscalPeriod, inst.ScheduleVersion, current)
		tag, err := tx.Exec(ctx, `
			INSERT INTO prepayment_recognition_instances (
				recognition_instance_id, tenant_id, schedule_id, fiscal_period,
				recognized_amount, journal_id, recognized_at, recognized_by_principal_id, schedule_version
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (schedule_id, fiscal_period) DO NOTHING
		`, inst.RecognitionInstanceID, tenantID, inst.ScheduleID, inst.FiscalPeriod,
			inst.RecognizedAmount, inst.JournalID, inst.RecognizedAt, inst.RecognizedByPrincipalID, recognitionScheduleVersion(inst.ScheduleVersion, current))
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			created = false
			row := tx.QueryRow(ctx, `SELECT `+prepaymentRecognitionColumns+` FROM prepayment_recognition_instances WHERE tenant_id = $3 AND schedule_id = $1 AND fiscal_period = $2`, inst.ScheduleID, inst.FiscalPeriod, tenantOf(ctx))
			existing, err := scanPrepaymentRecognition(row)
			if err != nil {
				return err
			}
			*inst = *existing
			return nil
		}
		created = true
		// Only a recognition this call recorded is a new fact; a replayed period above publishes nothing.
		f, err := prepaymentScheduleFacts(ctx, tx, tenantID, inst.ScheduleID)
		if err != nil {
			return err
		}
		var amount string
		if err := tx.QueryRow(ctx, `SELECT recognized_amount::text FROM prepayment_recognition_instances WHERE tenant_id = $1 AND recognition_instance_id = $2`,
			tenantID, inst.RecognitionInstanceID).Scan(&amount); err != nil {
			return err
		}
		kind := "PERIODIC"
		if inst.FiscalPeriod == domain.TerminationPseudoPeriod {
			kind = "TERMINATION_SETTLEMENT"
		}
		return s.enqueuePrepaymentEvent(ctx, tx, "period-posted", tenantID, f.legalEntityID, inst.ScheduleID, inst.RecognizedByPrincipalID, map[string]any{
			"recognition_instance_id":    inst.RecognitionInstanceID,
			"schedule_id":                inst.ScheduleID,
			"legal_entity_id":            f.legalEntityID,
			"fiscal_period":              inst.FiscalPeriod,
			"recognition_kind":           kind,
			"recognized_amount":          amount,
			"recognized_total":           f.recognized,
			"remaining_balance":          f.remaining,
			"currency_code":              f.currency,
			"journal_id":                 inst.JournalID,
			"recognized_at":              inst.RecognizedAt,
			"recognized_by_principal_id": inst.RecognizedByPrincipalID,
		})
	})
	if err != nil {
		return false, err
	}
	return created, nil
}

func (s *PgStore) ListPrepaymentRecognitions(ctx context.Context, scheduleID string) ([]domain.PrepaymentRecognitionInstance, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.PrepaymentRecognitionInstance
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+prepaymentRecognitionColumns+` FROM prepayment_recognition_instances WHERE tenant_id = $2 AND schedule_id = $1 ORDER BY fiscal_period ASC`, scheduleID, tenantOf(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			inst, err := scanPrepaymentRecognition(rows)
			if err != nil {
				return err
			}
			out = append(out, *inst)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ── ACC-09 (Allocation Engine) ───────────────────────────────────────────────────

const allocationRuleColumns = `
	rule_version_id, rule_id, version, tenant_id, legal_entity_id, name,
	source_account_code, status, created_at, created_by_principal_id,
	approved_at, approved_by_principal_id, effective_to, COALESCE(currency_code, '')`

func scanAllocationRule(row pgx.Row) (*domain.AllocationRule, error) {
	var rule domain.AllocationRule
	if err := row.Scan(
		&rule.RuleVersionID, &rule.RuleID, &rule.Version, &rule.TenantID, &rule.LegalEntityID, &rule.Name,
		&rule.SourceAccountCode, &rule.Status, &rule.CreatedAt, &rule.CreatedByPrincipalID,
		&rule.ApprovedAt, &rule.ApprovedByPrincipalID, &rule.EffectiveTo, &rule.CurrencyCode,
	); err != nil {
		return nil, err
	}
	return &rule, nil
}

func (s *PgStore) loadAllocationDrivers(ctx context.Context, tx pgx.Tx, ruleVersionID string) ([]domain.AllocationDriver, error) {
	// allocation_rule_drivers has no tenant_id of its own: it is scoped through its parent rule version.
	rows, err := tx.Query(ctx, `SELECT recipient_account_code, weight_percentage FROM allocation_rule_drivers
		WHERE rule_version_id = $1 AND rule_version_id IN (SELECT rule_version_id FROM allocation_rules WHERE tenant_id = $2)
		ORDER BY recipient_account_code`, ruleVersionID, tenantOf(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.AllocationDriver
	for rows.Next() {
		var d domain.AllocationDriver
		if err := rows.Scan(&d.RecipientAccountCode, &d.WeightPercentage); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// CreateAllocationRule inserts a new rule version (rule.RuleVersionID and
// rule.RuleID must both already be set — a first-ever rule sets RuleID to
// a fresh UUID matching RuleVersionID; a superseding version reuses the
// PRIOR rule's RuleID) plus its driver rows, in one transaction, and claims
// idempotencyKey for it, exactly as CreateAccrualSchedule.
func (s *PgStore) CreateAllocationRule(ctx context.Context, rule *domain.AllocationRule, idempotencyKey, requestHash string) (replay bool, err error) {
	return s.createWithClaim(ctx, idempotencyKey, CommandCreateAllocationRule, requestHash, targetAllocationRule, rule.RuleVersionID,
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				INSERT INTO allocation_rules (
					rule_version_id, rule_id, version, tenant_id, legal_entity_id, name,
					source_account_code, status, created_at, created_by_principal_id, currency_code
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11, ''))
			`, rule.RuleVersionID, rule.RuleID, rule.Version, svcmiddleware.TenantFromContext(ctx), rule.LegalEntityID, rule.Name,
				rule.SourceAccountCode, rule.Status, rule.CreatedAt, rule.CreatedByPrincipalID, rule.CurrencyCode)
			if err != nil {
				return err
			}
			return insertAllocationDrivers(ctx, tx, rule.RuleVersionID, rule.Drivers)
		},
		func(tx pgx.Tx, id string) error {
			existing, err := scanAllocationRule(tx.QueryRow(ctx, `SELECT `+allocationRuleColumns+` FROM allocation_rules WHERE tenant_id = $2 AND rule_version_id = $1`, id, tenantOf(ctx)))
			if err != nil {
				return err
			}
			if existing.Drivers, err = s.loadAllocationDrivers(ctx, tx, id); err != nil {
				return err
			}
			*rule = *existing
			return nil
		})
}

// insertAllocationDrivers writes every driver of one rule version in a single
// statement rather than one round trip per driver.
func insertAllocationDrivers(ctx context.Context, tx pgx.Tx, ruleVersionID string, drivers []domain.AllocationDriver) error {
	if len(drivers) == 0 {
		return nil
	}
	codes := make([]string, len(drivers))
	weights := make([]float64, len(drivers))
	for i, d := range drivers {
		codes[i], weights[i] = d.RecipientAccountCode, d.WeightPercentage
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO allocation_rule_drivers (rule_version_id, recipient_account_code, weight_percentage)
		SELECT $1, d.code, d.weight FROM unnest($2::text[], $3::float8[]) AS d(code, weight)
	`, ruleVersionID, codes, weights)
	return err
}

func (s *PgStore) GetCurrentAllocationRule(ctx context.Context, ruleID string) (*domain.AllocationRule, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var rule *domain.AllocationRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+allocationRuleColumns+` FROM allocation_rules WHERE tenant_id = $2 AND rule_id = $1 AND effective_to IS NULL`, ruleID, tenantOf(ctx))
		var err error
		rule, err = scanAllocationRule(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAllocationRuleNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		rule.Drivers, err = s.loadAllocationDrivers(ctx, tx, rule.RuleVersionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rule, nil
}

func (s *PgStore) GetAllocationRuleVersion(ctx context.Context, ruleVersionID string) (*domain.AllocationRule, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var rule *domain.AllocationRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+allocationRuleColumns+` FROM allocation_rules WHERE tenant_id = $2 AND rule_version_id = $1`, ruleVersionID, tenantOf(ctx))
		var err error
		rule, err = scanAllocationRule(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAllocationRuleNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		rule.Drivers, err = s.loadAllocationDrivers(ctx, tx, rule.RuleVersionID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rule, nil
}

func (s *PgStore) ListAllocationRules(ctx context.Context, legalEntityID string) ([]domain.AllocationRule, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.AllocationRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+allocationRuleColumns+` FROM allocation_rules WHERE tenant_id = $1 AND legal_entity_id = $2 AND effective_to IS NULL ORDER BY created_at DESC`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var rules []domain.AllocationRule
		for rows.Next() {
			rule, err := scanAllocationRule(rows)
			if err != nil {
				return err
			}
			rules = append(rules, *rule)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for i := range rules {
			drivers, err := s.loadAllocationDrivers(ctx, tx, rules[i].RuleVersionID)
			if err != nil {
				return err
			}
			rules[i].Drivers = drivers
		}
		out = rules
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// loadAllocationRuleVersion is the transitionWithClaim/createWithClaim load
// callback shared by Approve/Supersede: on a replay, *rule is overwritten
// with the version as it now stands (header plus drivers), the same
// contract CreateAllocationRule gives.
func (s *PgStore) loadAllocationRuleVersion(ctx context.Context, tx pgx.Tx, rule *domain.AllocationRule, id string) error {
	existing, err := scanAllocationRule(tx.QueryRow(ctx, `SELECT `+allocationRuleColumns+` FROM allocation_rules WHERE tenant_id = $2 AND rule_version_id = $1`, id, tenantOf(ctx)))
	if err != nil {
		return err
	}
	if existing.Drivers, err = s.loadAllocationDrivers(ctx, tx, id); err != nil {
		return err
	}
	*rule = *existing
	return nil
}

// ApproveAllocationRule moves rule from DRAFT to APPROVED, claiming
// idempotencyKey in the same transaction (SPEC_DEVIATIONS A11).
func (s *PgStore) ApproveAllocationRule(ctx context.Context, rule *domain.AllocationRule, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error) {
	return s.transitionWithClaim(ctx, idempotencyKey, CommandApproveAllocationRule, requestHash, targetAllocationRule, rule.RuleVersionID,
		func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `
				UPDATE allocation_rules SET status = $1, approved_at = $2, approved_by_principal_id = $3
				WHERE tenant_id = $6 AND rule_version_id = $4 AND status = $5
			`, domain.AllocationRuleStatusApproved, at, principalID, rule.RuleVersionID, domain.AllocationRuleStatusDraft, tenantOf(ctx))
			if err != nil {
				return mapPgError(err)
			}
			if tag.RowsAffected() == 0 {
				return domain.ErrInvalidAllocationRuleTransition
			}
			return nil
		},
		func(tx pgx.Tx, id string) error { return s.loadAllocationRuleVersion(ctx, tx, rule, id) })
}

// ActivateAllocationRule moves APPROVED -> ACTIVE on the first successful
// execution — a no-op (not an error) if already ACTIVE, same posture as
// ACC-07/08's schedule activation.
//
// Only the call that moves the version publishes accounting.allocation-rule.activated (tracker PC-03d, ACC-09
// AllocationRuleActivated), in the same transaction; actorID is whoever ran the first execution.
func (s *PgStore) ActivateAllocationRule(ctx context.Context, ruleVersionID, correlationID, actorID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var ruleID, legalEntityID, name, sourceAccount, currency, approvedBy string
		var version int
		err := tx.QueryRow(ctx, `
			UPDATE allocation_rules SET status = $1
			WHERE tenant_id = $4 AND rule_version_id = $2 AND status = $3
			RETURNING rule_id::text, version, legal_entity_id, name, source_account_code, COALESCE(currency_code, ''), COALESCE(approved_by_principal_id, '')
		`, domain.AllocationRuleStatusActive, ruleVersionID, domain.AllocationRuleStatusApproved, tenantOf(ctx)).
			Scan(&ruleID, &version, &legalEntityID, &name, &sourceAccount, &currency, &approvedBy)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already ACTIVE (or not this tenant's): nothing moved, nothing to publish
		}
		if err != nil {
			return mapPgError(err)
		}
		drivers := []map[string]any{}
		rows, err := tx.Query(ctx, `
			SELECT d.recipient_account_code, d.weight_percentage::text
			  FROM allocation_rule_drivers d JOIN allocation_rules r ON r.rule_version_id = d.rule_version_id
			 WHERE r.tenant_id = $1 AND d.rule_version_id = $2 ORDER BY d.recipient_account_code`, tenantID, ruleVersionID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var account, weight string
			if err := rows.Scan(&account, &weight); err != nil {
				rows.Close()
				return err
			}
			drivers = append(drivers, map[string]any{"recipient_account_code": account, "weight_percentage": weight})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		return s.enqueueFact(ctx, tx, "allocation-rule", "activated", tenantID, legalEntityID, ruleID, correlationID, actorID, map[string]any{
			"rule_id":                   ruleID,
			"rule_version_id":           ruleVersionID,
			"version":                   version,
			"legal_entity_id":           legalEntityID,
			"name":                      name,
			"source_account_code":       sourceAccount,
			"currency_code":             currency,
			"drivers":                   drivers,
			"approved_by_principal_id":  approvedBy,
			"activated_by_principal_id": actorID,
			"activated_at":              time.Now().UTC(),
		})
	})
}

// allocationRunFacts is what every allocation-run event reads back from the rows: amounts as exact NUMERIC text,
// the rule version's currency, and the recorded result lines with their total.
type allocationRunFacts struct {
	legalEntityID, ruleID, ruleVersionID, fiscalPeriod, sourceAccount string
	sourceAmount, allocatedTotal, currency, status                    string
	lines                                                             []map[string]any
}

// loadAllocationRunFacts locks the run row (FOR UPDATE OF r) so the status it returns is the one the caller's guarded
// UPDATE will see.
func loadAllocationRunFacts(ctx context.Context, tx pgx.Tx, tenantID, runID string) (f allocationRunFacts, err error) {
	err = tx.QueryRow(ctx, `
		SELECT r.legal_entity_id, r.rule_id::text, r.rule_version_id::text, r.fiscal_period, r.source_account_code,
		       r.source_amount::text, COALESCE(ru.currency_code, ''), r.status
		  FROM allocation_runs r JOIN allocation_rules ru ON ru.tenant_id = r.tenant_id AND ru.rule_version_id = r.rule_version_id
		 WHERE r.tenant_id = $1 AND r.run_id = $2
		   FOR UPDATE OF r`, tenantID, runID).
		Scan(&f.legalEntityID, &f.ruleID, &f.ruleVersionID, &f.fiscalPeriod, &f.sourceAccount, &f.sourceAmount, &f.currency, &f.status)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, domain.ErrAllocationRunNotFound
	}
	if err != nil {
		return f, err
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(allocated_amount), 0)::numeric(18,2)::text FROM allocation_run_result_lines WHERE tenant_id = $1 AND run_id = $2`,
		tenantID, runID).Scan(&f.allocatedTotal); err != nil {
		return f, err
	}
	rows, err := tx.Query(ctx, `SELECT recipient_account_code, allocated_amount::text FROM allocation_run_result_lines WHERE tenant_id = $1 AND run_id = $2 ORDER BY recipient_account_code`,
		tenantID, runID)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	f.lines = []map[string]any{}
	for rows.Next() {
		var account, amount string
		if err := rows.Scan(&account, &amount); err != nil {
			return f, err
		}
		f.lines = append(f.lines, map[string]any{"recipient_account_code": account, "allocated_amount": amount})
	}
	return f, rows.Err()
}

// SupersedeAllocationRule is ACC-09's own SupersedeAllocationRule command
// — one transaction that end-dates the rule_id's current APPROVED/ACTIVE
// version (status -> SUPERSEDED, effective_to -> now) and inserts the
// replacement as a new DRAFT version one higher, under the SAME rule_id.
//
// The guarded UPDATE's own WHERE clause (status IN ('APPROVED','ACTIVE')
// AND effective_to IS NULL) is the first line of defense against
// superseding a rule with nothing current to replace; the migration's own
// idx_allocation_rules_current_version UNIQUE(rule_id) WHERE effective_to
// IS NULL is the second, database-enforced one — even a race between two
// concurrent supersede attempts cannot leave two current versions.
// SupersedeAllocationRule claims idempotencyKey exactly as
// CreateAllocationRule does (SPEC_DEVIATIONS A11): it mints a new version
// (newVersion.RuleVersionID) on every call, so unlike the pure transitions
// above it uses createWithClaim, not transitionWithClaim. requestHash must
// therefore be computed from the request body (plus ruleID, which the body
// does not carry), never from newVersion.RuleVersionID — the caller mints a
// fresh one on every attempt, including a retry, so folding it into the hash
// would make a retry never match its own first attempt.
func (s *PgStore) SupersedeAllocationRule(ctx context.Context, ruleID string, newVersion *domain.AllocationRule, supersededAt time.Time, idempotencyKey, requestHash string) (replay bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	return s.createWithClaim(ctx, idempotencyKey, CommandSupersedeAllocationRule, requestHash, targetAllocationRule, newVersion.RuleVersionID,
		func(tx pgx.Tx) error {
			var currentVersion int
			err := tx.QueryRow(ctx, `
				UPDATE allocation_rules SET status = $1, effective_to = $2
				WHERE tenant_id = $6 AND rule_id = $3 AND effective_to IS NULL AND status IN ($4, $5)
				RETURNING version
			`, domain.AllocationRuleStatusSuperseded, supersededAt, ruleID,
				domain.AllocationRuleStatusApproved, domain.AllocationRuleStatusActive, tenantOf(ctx),
			).Scan(&currentVersion)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrNoCurrentRuleToSupersede
			}
			if err != nil {
				return mapPgError(err)
			}

			newVersion.Version = currentVersion + 1
			if _, err := tx.Exec(ctx, `
				INSERT INTO allocation_rules (
					rule_version_id, rule_id, version, tenant_id, legal_entity_id, name,
					source_account_code, status, created_at, created_by_principal_id, currency_code
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11, ''))
			`, newVersion.RuleVersionID, ruleID, newVersion.Version, tenantID, newVersion.LegalEntityID, newVersion.Name,
				newVersion.SourceAccountCode, domain.AllocationRuleStatusDraft, newVersion.CreatedAt, newVersion.CreatedByPrincipalID,
				newVersion.CurrencyCode); err != nil {
				return mapPgError(err)
			}
			return mapPgError(insertAllocationDrivers(ctx, tx, newVersion.RuleVersionID, newVersion.Drivers))
		},
		func(tx pgx.Tx, id string) error { return s.loadAllocationRuleVersion(ctx, tx, newVersion, id) })
}

const allocationRunColumns = `
	run_id, tenant_id, legal_entity_id, rule_id, rule_version_id, fiscal_period,
	source_account_code, source_amount, status, journal_id, failure_reason,
	created_at, created_by_principal_id, calculated_at, posted_at`

func scanAllocationRun(row pgx.Row) (*domain.AllocationRun, error) {
	var run domain.AllocationRun
	if err := row.Scan(
		&run.RunID, &run.TenantID, &run.LegalEntityID, &run.RuleID, &run.RuleVersionID, &run.FiscalPeriod,
		&run.SourceAccountCode, &run.SourceAmount, &run.Status, &run.JournalID, &run.FailureReason,
		&run.CreatedAt, &run.CreatedByPrincipalID, &run.CalculatedAt, &run.PostedAt,
	); err != nil {
		return nil, err
	}
	return &run, nil
}

func (s *PgStore) CreateAllocationRun(ctx context.Context, run *domain.AllocationRun) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO allocation_runs (
				run_id, tenant_id, legal_entity_id, rule_id, rule_version_id, fiscal_period,
				source_account_code, source_amount, status, created_at, created_by_principal_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`, run.RunID, tenantID, run.LegalEntityID, run.RuleID, run.RuleVersionID, run.FiscalPeriod,
			run.SourceAccountCode, run.SourceAmount, run.Status, run.CreatedAt, run.CreatedByPrincipalID)
		return mapPgError(err)
	})
}

// GetAllocationRunByRuleAndPeriod is ACC-09's idempotency check for
// ExecuteAllocation — the spec's own negative path, "Rerun duplicates
// posting," relies on this returning the ONE existing run for
// (rule_id, fiscal_period) rather than a caller creating a second one.
func (s *PgStore) GetAllocationRunByRuleAndPeriod(ctx context.Context, ruleID, fiscalPeriod string) (*domain.AllocationRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var run *domain.AllocationRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+allocationRunColumns+` FROM allocation_runs WHERE tenant_id = $3 AND rule_id = $1 AND fiscal_period = $2`, ruleID, fiscalPeriod, tenantOf(ctx))
		var err error
		run, err = scanAllocationRun(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAllocationRunNotFound
		}
		return mapPgError(err)
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

func (s *PgStore) GetAllocationRun(ctx context.Context, runID string) (*domain.AllocationRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var run *domain.AllocationRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+allocationRunColumns+` FROM allocation_runs WHERE tenant_id = $2 AND run_id = $1`, runID, tenantOf(ctx))
		var err error
		run, err = scanAllocationRun(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAllocationRunNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		rows, err := tx.Query(ctx, `SELECT result_line_id, run_id, recipient_account_code, allocated_amount FROM allocation_run_result_lines WHERE tenant_id = $2 AND run_id = $1 ORDER BY recipient_account_code`, runID, tenantOf(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l domain.AllocationResultLine
			if err := rows.Scan(&l.ResultLineID, &l.RunID, &l.RecipientAccountCode, &l.AllocatedAmount); err != nil {
				return err
			}
			run.ResultLines = append(run.ResultLines, l)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

// MarkAllocationRunCalculated moves a PLANNED run to CALCULATED and publishes accounting.allocation-run.calculated
// (tracker PC-03d, ACC-09 AllocationRunCalculated) in the same transaction, with the result lines already recorded and
// their total beside the source amount. Only PLANNED moves: a run past it is refused and publishes nothing.
func (s *PgStore) MarkAllocationRunCalculated(ctx context.Context, runID string, sourceAmount float64, at time.Time, correlationID, actorID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE allocation_runs SET status = $1, source_amount = $2, calculated_at = $3 WHERE tenant_id = $5 AND run_id = $4 AND status = $6`,
			domain.AllocationRunStatusCalculated, sourceAmount, at, runID, tenantOf(ctx), domain.AllocationRunStatusPlanned)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			if _, err := loadAllocationRunFacts(ctx, tx, tenantID, runID); err != nil {
				return err
			}
			return domain.ErrInvalidAllocationRunTransition
		}
		f, err := loadAllocationRunFacts(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		return s.enqueueFact(ctx, tx, "allocation-run", "calculated", tenantID, f.legalEntityID, runID, correlationID, actorID, map[string]any{
			"run_id":                     runID,
			"rule_id":                    f.ruleID,
			"rule_version_id":            f.ruleVersionID,
			"legal_entity_id":            f.legalEntityID,
			"fiscal_period":              f.fiscalPeriod,
			"source_account_code":        f.sourceAccount,
			"source_amount":              f.sourceAmount,
			"allocated_total":            f.allocatedTotal,
			"currency_code":              f.currency,
			"result_lines":               f.lines,
			"calculated_by_principal_id": actorID,
			"calculated_at":              at,
		})
	})
}

// MarkAllocationRunPosted marks the run POSTED and, in the same transaction,
// enqueues ACC-09's AllocationPosted event (SPEC_DEVIATIONS A12, §23: "ACC-09
// | Recognition/AllocationDue; Recognition/AllocationPosted"). run is the
// run as it stood before this call (POSTED fields are not yet set on it);
// the event itself carries the final journalID/postedAt this call records.
func (s *PgStore) MarkAllocationRunPosted(ctx context.Context, run *domain.AllocationRun, journalID string, at time.Time, correlationID, actorID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// Only a run not yet POSTED moves (tracker PC-03d): two reprocesses of one FAILED run racing would otherwise
		// both mark it posted and publish twice. The loser finds it POSTED and publishes nothing.
		tag, err := tx.Exec(ctx, `UPDATE allocation_runs SET status = $1, journal_id = $2, posted_at = $3 WHERE tenant_id = $5 AND run_id = $4 AND status <> $1`,
			domain.AllocationRunStatusPosted, journalID, at, run.RunID, tenantOf(ctx))
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			f, err := loadAllocationRunFacts(ctx, tx, tenantID, run.RunID)
			if err != nil {
				return err
			}
			if f.status == domain.AllocationRunStatusPosted {
				return nil
			}
			return domain.ErrInvalidAllocationRunTransition
		}
		env, err := envelope.New(envelope.Spec{
			Type:            "com.zoikosuite.accounting.allocation-run.posted",
			Service:         "financial-close-svc",
			SchemaVersion:   "1.0.0",
			OccurredAt:      at,
			TenantID:        tenantID,
			LegalEntityID:   run.LegalEntityID,
			AggregateType:   "allocation-run",
			AggregateID:     run.RunID,
			CorrelationID:   correlationID,
			ActorID:         actorID,
			ResidencyRegion: s.eventRegion,
			Classification:  envelope.Confidential,
			Data: map[string]any{
				"run_id":              run.RunID,
				"rule_id":             run.RuleID,
				"rule_version_id":     run.RuleVersionID,
				"legal_entity_id":     run.LegalEntityID,
				"fiscal_period":       run.FiscalPeriod,
				"source_account_code": run.SourceAccountCode,
				"source_amount":       run.SourceAmount,
				"journal_id":          journalID,
				"posted_at":           at,
			},
		})
		if err != nil {
			return fmt.Errorf("build allocation-run.posted event: %w", err)
		}
		if err := outbox.Enqueue(ctx, tx, env); err != nil {
			return fmt.Errorf("enqueue allocation-run.posted event: %w", err)
		}
		return nil
	})
}

// MarkAllocationRunFailed records a failed posting attempt and publishes accounting.allocation-run.failed (tracker
// PC-03d, ACC-09 AllocationRunFailed) in the same transaction. Each failed attempt is its own fact: a reprocess that
// fails again publishes again, with previous_status FAILED. A POSTED run is never marked failed.
func (s *PgStore) MarkAllocationRunFailed(ctx context.Context, runID, reason, correlationID, actorID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		f, err := loadAllocationRunFacts(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		if f.status == domain.AllocationRunStatusPosted {
			return domain.ErrInvalidAllocationRunTransition
		}
		if _, err := tx.Exec(ctx, `UPDATE allocation_runs SET status = $1, failure_reason = $2 WHERE tenant_id = $4 AND run_id = $3`,
			domain.AllocationRunStatusFailed, reason, runID, tenantOf(ctx)); err != nil {
			return mapPgError(err)
		}
		return s.enqueueFact(ctx, tx, "allocation-run", "failed", tenantID, f.legalEntityID, runID, correlationID, actorID, map[string]any{
			"run_id":                 runID,
			"rule_id":                f.ruleID,
			"rule_version_id":        f.ruleVersionID,
			"legal_entity_id":        f.legalEntityID,
			"fiscal_period":          f.fiscalPeriod,
			"source_amount":          f.sourceAmount,
			"currency_code":          f.currency,
			"failure_reason":         reason,
			"previous_status":        f.status,
			"failed_by_principal_id": actorID,
			"failed_at":              time.Now().UTC(),
		})
	})
}

// CreateAllocationResultLines persists the run's calculation evidence —
// append-only (migration 000007), inserted once per run.
func (s *PgStore) CreateAllocationResultLines(ctx context.Context, runID string, lines []domain.AllocationResultLine) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		for _, l := range lines {
			if _, err := tx.Exec(ctx, `
				INSERT INTO allocation_run_result_lines (result_line_id, tenant_id, run_id, recipient_account_code, allocated_amount)
				VALUES ($1, $2, $3, $4, $5)
			`, l.ResultLineID, tenantID, runID, l.RecipientAccountCode, l.AllocatedAmount); err != nil {
				return mapPgError(err)
			}
		}
		return nil
	})
}

// ListAllocationExceptions answers ACC-09's own ListAllocationExceptions
// query — every FAILED run for the legal entity, the closest real
// equivalent to an "exception list" this v1 tracks.
func (s *PgStore) ListAllocationExceptions(ctx context.Context, legalEntityID string) ([]domain.AllocationRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.AllocationRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+allocationRunColumns+` FROM allocation_runs WHERE tenant_id = $1 AND legal_entity_id = $2 AND status = $3 ORDER BY created_at DESC`,
			tenantID, legalEntityID, domain.AllocationRunStatusFailed)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			run, err := scanAllocationRun(rows)
			if err != nil {
				return err
			}
			out = append(out, *run)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ── ACC-10 (Foreign Currency Revaluation) ────────────────────────────────────────

const fxRunColumns = `
	run_id, tenant_id, legal_entity_id, fiscal_period, fx_gain_loss_account_code,
	status, reversal_of_run_id, journal_id, created_at, created_by_principal_id,
	approved_at, approved_by_principal_id, posted_at, posted_by_principal_id, COALESCE(currency_code, '')`

func scanFXRun(row pgx.Row) (*domain.FXRevaluationRun, error) {
	var run domain.FXRevaluationRun
	if err := row.Scan(
		&run.RunID, &run.TenantID, &run.LegalEntityID, &run.FiscalPeriod, &run.FXGainLossAccountCode,
		&run.Status, &run.ReversalOfRunID, &run.JournalID, &run.CreatedAt, &run.CreatedByPrincipalID,
		&run.ApprovedAt, &run.ApprovedByPrincipalID, &run.PostedAt, &run.PostedByPrincipalID, &run.CurrencyCode,
	); err != nil {
		return nil, err
	}
	return &run, nil
}

// CreateFXRevaluationRun persists a new (non-reversal) ACC-10 run and its
// items and claims idempotencyKey for it, exactly as CreateAccrualSchedule.
func (s *PgStore) CreateFXRevaluationRun(ctx context.Context, run *domain.FXRevaluationRun, idempotencyKey, requestHash string) (replay bool, err error) {
	return s.createWithClaim(ctx, idempotencyKey, CommandStartRevaluation, requestHash, targetFXRevaluationRun, run.RunID,
		func(tx pgx.Tx) error {
			if err := insertFXRun(ctx, tx, svcmiddleware.TenantFromContext(ctx), run); err != nil {
				return err
			}
			return s.enqueueFXCalculated(ctx, tx, run)
		},
		func(tx pgx.Tx, id string) error {
			existing, err := loadFXRun(ctx, tx, id)
			if err != nil {
				return err
			}
			*run = *existing
			return nil
		})
}

// CreateFXReversalRun persists the run reversing *run.ReversalOfRunID — at
// most one per prior run (migration 000021's fx_revaluation_runs_one_reversal).
// When a reversal already exists, *run is overwritten with it and replay is
// true: reversing a posted revaluation twice would undo it twice. A concurrent
// first attempt that loses the index race retries once and replays the
// winner's reversal.
func (s *PgStore) CreateFXReversalRun(ctx context.Context, run *domain.FXRevaluationRun) (replay bool, err error) {
	if run.ReversalOfRunID == nil {
		return false, domain.ErrInvalidFXRevaluationTransition
	}
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	attempt := func() (bool, error) {
		replayed := false
		err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			var existingID string
			err := tx.QueryRow(ctx, `SELECT run_id::text FROM fx_revaluation_runs WHERE tenant_id = $1 AND reversal_of_run_id = $2`,
				tenantID, *run.ReversalOfRunID).Scan(&existingID)
			if err == nil {
				existing, err := loadFXRun(ctx, tx, existingID)
				if err != nil {
					return err
				}
				*run, replayed = *existing, true
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err := insertFXRun(ctx, tx, tenantID, run); err != nil {
				return err
			}
			return s.enqueueFXCalculated(ctx, tx, run)
		})
		return replayed, err
	}
	replay, err = attempt()
	if isUniqueViolation(err, "fx_revaluation_runs_one_reversal") {
		replay, err = attempt()
	}
	return replay, mapPgError(err)
}

// fxRunFacts is what every FX revaluation event reads back from the rows (tracker PC-03e): the items with every
// amount and rate as exact NUMERIC text, and the net gain the posting journal books to the gain/loss account (an
// asset's adjustment is a gain, a liability's a loss; other account types post nothing, as fxRevaluationJournalLines).
type fxRunFacts struct {
	legalEntityID, fiscalPeriod, gainLossAccount, currency, reversalOf, netGain string
	items                                                                       []map[string]any
}

func loadFXRunFacts(ctx context.Context, tx pgx.Tx, tenantID, runID string) (f fxRunFacts, err error) {
	err = tx.QueryRow(ctx, `
		SELECT r.legal_entity_id, r.fiscal_period, r.fx_gain_loss_account_code, COALESCE(r.currency_code, ''),
		       COALESCE(r.reversal_of_run_id::text, ''),
		       (SELECT COALESCE(SUM(CASE i.account_type WHEN $3 THEN i.adjustment_amount WHEN $4 THEN -i.adjustment_amount ELSE 0 END), 0)
		          FROM fx_revaluation_items i WHERE i.tenant_id = r.tenant_id AND i.run_id = r.run_id)::numeric(18,2)::text
		  FROM fx_revaluation_runs r WHERE r.tenant_id = $1 AND r.run_id = $2`,
		tenantID, runID, domain.AccountTypeAsset, domain.AccountTypeLiability).
		Scan(&f.legalEntityID, &f.fiscalPeriod, &f.gainLossAccount, &f.currency, &f.reversalOf, &f.netGain)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, domain.ErrFXRevaluationRunNotFound
	}
	if err != nil {
		return f, err
	}
	rows, err := tx.Query(ctx, `
		SELECT account_code, account_type, currency_code, foreign_amount::text, book_amount::text, closing_rate::text,
		       revalued_amount::text, adjustment_amount::text
		  FROM fx_revaluation_items WHERE tenant_id = $1 AND run_id = $2 ORDER BY account_code, item_id`, tenantID, runID)
	if err != nil {
		return f, err
	}
	defer rows.Close()
	f.items = []map[string]any{}
	for rows.Next() {
		var code, typ, currency, foreign, book, rate, revalued, adjustment string
		if err := rows.Scan(&code, &typ, &currency, &foreign, &book, &rate, &revalued, &adjustment); err != nil {
			return f, err
		}
		f.items = append(f.items, map[string]any{
			"account_code": code, "account_type": typ, "currency_code": currency, "foreign_amount": foreign,
			"book_amount": book, "closing_rate": rate, "revalued_amount": revalued, "adjustment_amount": adjustment,
		})
	}
	return f, rows.Err()
}

// enqueueFXCalculated publishes accounting.fx-revaluation-run.calculated (ACC-10 RevaluationCalculated) for a run just
// inserted in tx: a run is calculated, and enters REVIEW, when it is created. A reversal run is calculated too, with
// reversal_of_run_id naming the run it undoes. Only the inserting call reaches here; a replay returns before it.
func (s *PgStore) enqueueFXCalculated(ctx context.Context, tx pgx.Tx, run *domain.FXRevaluationRun) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	f, err := loadFXRunFacts(ctx, tx, tenantID, run.RunID)
	if err != nil {
		return err
	}
	return s.enqueueFact(ctx, tx, "fx-revaluation-run", "calculated", tenantID, f.legalEntityID, run.RunID,
		svcmiddleware.CorrelationIDFromContext(ctx), run.CreatedByPrincipalID, map[string]any{
			"run_id":                     run.RunID,
			"legal_entity_id":            f.legalEntityID,
			"fiscal_period":              f.fiscalPeriod,
			"fx_gain_loss_account_code":  f.gainLossAccount,
			"currency_code":              f.currency,
			"reversal_of_run_id":         f.reversalOf,
			"items":                      f.items,
			"net_gain":                   f.netGain,
			"status":                     run.Status,
			"calculated_by_principal_id": run.CreatedByPrincipalID,
			"calculated_at":              run.CreatedAt,
		})
}

// insertFXRun writes a run header and all of its items, the items in one
// set-based statement rather than one round trip per item.
func insertFXRun(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.FXRevaluationRun) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO fx_revaluation_runs (
			run_id, tenant_id, legal_entity_id, fiscal_period, fx_gain_loss_account_code,
			status, reversal_of_run_id, created_at, created_by_principal_id, currency_code
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, ''))
	`, run.RunID, tenantID, run.LegalEntityID, run.FiscalPeriod, run.FXGainLossAccountCode,
		run.Status, run.ReversalOfRunID, run.CreatedAt, run.CreatedByPrincipalID, run.CurrencyCode); err != nil {
		return err
	}
	if len(run.Items) == 0 {
		return nil
	}
	n := len(run.Items)
	ids, codes, types, currencies := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	foreign, book, rate, revalued, adjustment := make([]float64, n), make([]float64, n), make([]float64, n), make([]float64, n), make([]float64, n)
	for i, item := range run.Items {
		ids[i], codes[i], types[i], currencies[i] = item.ItemID, item.AccountCode, item.AccountType, item.CurrencyCode
		foreign[i], book[i], rate[i], revalued[i], adjustment[i] = item.ForeignAmount, item.BookAmount, item.ClosingRate, item.RevaluedAmount, item.AdjustmentAmount
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO fx_revaluation_items (
			item_id, tenant_id, run_id, account_code, account_type, currency_code,
			foreign_amount, book_amount, closing_rate, revalued_amount, adjustment_amount
		)
		SELECT i.id::uuid, $1, $2, i.code, i.acct_type, i.currency, i.foreign_amount, i.book, i.rate, i.revalued, i.adjustment
		FROM unnest($3::text[], $4::text[], $5::text[], $6::text[],
		            $7::float8[], $8::float8[], $9::float8[], $10::float8[], $11::float8[])
		     AS i(id, code, acct_type, currency, foreign_amount, book, rate, revalued, adjustment)
	`, tenantID, run.RunID, ids, codes, types, currencies, foreign, book, rate, revalued, adjustment)
	return err
}

// loadFXRun reads one run and its items inside tx.
func loadFXRun(ctx context.Context, tx pgx.Tx, runID string) (*domain.FXRevaluationRun, error) {
	run, err := scanFXRun(tx.QueryRow(ctx, `SELECT `+fxRunColumns+` FROM fx_revaluation_runs WHERE tenant_id = $2 AND run_id = $1`, runID, tenantOf(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrFXRevaluationRunNotFound
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	rows, err := tx.Query(ctx, `
		SELECT item_id, run_id, account_code, account_type, currency_code,
		       foreign_amount, book_amount, closing_rate, revalued_amount, adjustment_amount
		FROM fx_revaluation_items WHERE tenant_id = $2 AND run_id = $1 ORDER BY account_code
	`, runID, tenantOf(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item domain.FXRevaluationItem
		if err := rows.Scan(
			&item.ItemID, &item.RunID, &item.AccountCode, &item.AccountType, &item.CurrencyCode,
			&item.ForeignAmount, &item.BookAmount, &item.ClosingRate, &item.RevaluedAmount, &item.AdjustmentAmount,
		); err != nil {
			return nil, err
		}
		run.Items = append(run.Items, item)
	}
	return run, rows.Err()
}

func (s *PgStore) GetFXRevaluationRun(ctx context.Context, runID string) (*domain.FXRevaluationRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var run *domain.FXRevaluationRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		run, err = loadFXRun(ctx, tx, runID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

func (s *PgStore) ListFXRevaluationRuns(ctx context.Context, legalEntityID, fiscalPeriod string) ([]domain.FXRevaluationRun, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.FXRevaluationRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+fxRunColumns+` FROM fx_revaluation_runs WHERE tenant_id = $1 AND legal_entity_id = $2 AND fiscal_period = $3 ORDER BY created_at DESC`,
			tenantID, legalEntityID, fiscalPeriod)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			run, err := scanFXRun(rows)
			if err != nil {
				return err
			}
			out = append(out, *run)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ApproveFXRevaluationRun moves run from REVIEW to APPROVED, claiming
// idempotencyKey in the same transaction (SPEC_DEVIATIONS A11).
func (s *PgStore) ApproveFXRevaluationRun(ctx context.Context, run *domain.FXRevaluationRun, principalID, idempotencyKey, requestHash string, at time.Time) (replay bool, err error) {
	return s.transitionWithClaim(ctx, idempotencyKey, CommandApproveFXRevaluation, requestHash, targetFXRevaluationRun, run.RunID,
		func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `
				UPDATE fx_revaluation_runs SET status = $1, approved_at = $2, approved_by_principal_id = $3
				WHERE tenant_id = $6 AND run_id = $4 AND status = $5
			`, domain.FXRevaluationStatusApproved, at, principalID, run.RunID, domain.FXRevaluationStatusReview, tenantOf(ctx))
			if err != nil {
				return mapPgError(err)
			}
			if tag.RowsAffected() == 0 {
				return domain.ErrInvalidFXRevaluationTransition
			}
			// ACC-10 RevaluationApproved (tracker PC-03e), in the transaction that records the approval.
			tenantID := tenantOf(ctx)
			f, err := loadFXRunFacts(ctx, tx, tenantID, run.RunID)
			if err != nil {
				return err
			}
			return s.enqueueFact(ctx, tx, "fx-revaluation-run", "approved", tenantID, f.legalEntityID, run.RunID,
				svcmiddleware.CorrelationIDFromContext(ctx), principalID, map[string]any{
					"run_id":                   run.RunID,
					"legal_entity_id":          f.legalEntityID,
					"fiscal_period":            f.fiscalPeriod,
					"reversal_of_run_id":       f.reversalOf,
					"net_gain":                 f.netGain,
					"currency_code":            f.currency,
					"approved_by_principal_id": principalID,
					"approved_at":              at,
				})
		},
		func(tx pgx.Tx, id string) error {
			existing, err := loadFXRun(ctx, tx, id)
			if err != nil {
				return err
			}
			*run = *existing
			return nil
		})
}

// MarkFXRevaluationPosted marks the run POSTED and, in the same transaction,
// enqueues ACC-10's RevaluationPosted event (SPEC_DEVIATIONS A12, §23:
// "ACC-10 | RevaluationCalculated; RevaluationPosted"). legalEntityID is
// the run's own (not caller input) — passed in because the handler already
// has it loaded and this call is keyed on runID alone.
func (s *PgStore) MarkFXRevaluationPosted(ctx context.Context, runID, legalEntityID, journalID, principalID string, at time.Time, correlationID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE fx_revaluation_runs SET status = $1, journal_id = $2, posted_at = $3, posted_by_principal_id = $4
			WHERE tenant_id = $7 AND run_id = $5 AND status = $6
		`, domain.FXRevaluationStatusPosted, journalID, at, principalID, runID, domain.FXRevaluationStatusApproved, tenantOf(ctx))
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInvalidFXRevaluationTransition
		}
		env, err := envelope.New(envelope.Spec{
			Type:            "com.zoikosuite.accounting.fx-revaluation-run.posted",
			Service:         "financial-close-svc",
			SchemaVersion:   "1.0.0",
			OccurredAt:      at,
			TenantID:        tenantID,
			LegalEntityID:   legalEntityID,
			AggregateType:   "fx-revaluation-run",
			AggregateID:     runID,
			CorrelationID:   correlationID,
			ActorID:         principalID,
			ResidencyRegion: s.eventRegion,
			Classification:  envelope.Confidential,
			Data: map[string]any{
				"run_id":          runID,
				"legal_entity_id": legalEntityID,
				"journal_id":      journalID,
				"posted_at":       at,
			},
		})
		if err != nil {
			return fmt.Errorf("build fx-revaluation-run.posted event: %w", err)
		}
		if err := outbox.Enqueue(ctx, tx, env); err != nil {
			return fmt.Errorf("enqueue fx-revaluation-run.posted event: %w", err)
		}
		// ACC-10 RevaluationReversed (tracker PC-03e): a prior revaluation is undone when its reversal run posts, not
		// when the reversal is calculated or approved. Published on the prior run's aggregate, in this transaction.
		f, err := loadFXRunFacts(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		if f.reversalOf == "" {
			return nil
		}
		return s.enqueueFact(ctx, tx, "fx-revaluation-run", "reversed", tenantID, legalEntityID, f.reversalOf, correlationID, principalID, map[string]any{
			"run_id":                   f.reversalOf,
			"reversal_run_id":          runID,
			"legal_entity_id":          legalEntityID,
			"fiscal_period":            f.fiscalPeriod,
			"reversing_journal_id":     journalID,
			"reversal_net_gain":        f.netGain,
			"currency_code":            f.currency,
			"reversed_by_principal_id": principalID,
			"reversed_at":              at,
		})
	})
}

// ACC-17's migration-batch store methods (CreateMigrationBatch,
// GetMigrationBatch(BySourceSystem), MarkMigrationBatchValidated,
// QuarantineMigrationBatch, ApproveMigrationBatch, MarkMigrationBatchPosted,
// MarkMigrationBatchReconciled, CertifyMigrationBatch,
// ListQuarantinedMigrationBatches) were retired here — see
// SPEC_DEVIATIONS.md A9. The migration_batches/migration_crosswalk_entries
// tables and their migrations are left in place (dead, unused, harmless).

// ── ACC-16 (Signed Financial Snapshot) ────────────────────────────────────────────

const financialSnapshotColumns = `
	snapshot_id, tenant_id, legal_entity_id, purpose, content, source_references,
	content_hash, signature, has_unresolved_exceptions, status, superseded_by_snapshot_id,
	created_at, created_by_principal_id, sealed_at, certified_at, certified_by_principal_id,
	certification_reason, superseded_at, signing_key_id`

func scanFinancialSnapshot(row pgx.Row) (*domain.FinancialSnapshot, error) {
	var s domain.FinancialSnapshot
	if err := row.Scan(
		&s.SnapshotID, &s.TenantID, &s.LegalEntityID, &s.Purpose, &s.Content, &s.SourceReferences,
		&s.ContentHash, &s.Signature, &s.HasUnresolvedExceptions, &s.Status, &s.SupersededBySnapshotID,
		&s.CreatedAt, &s.CreatedByPrincipalID, &s.SealedAt, &s.CertifiedAt, &s.CertifiedByPrincipalID,
		&s.CertificationReason, &s.SupersededAt, &s.SigningKeyID,
	); err != nil {
		return nil, err
	}
	return &s, nil
}

func (s *PgStore) CreateFinancialSnapshot(ctx context.Context, snap *domain.FinancialSnapshot) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error { return s.insertFinancialSnapshot(ctx, tx, tenantID, snap) })
}

// snapshotCommand names the claim of one of the two creates (plain and from-trial-balance), so a key used for one is a conflict
// for the other.
func snapshotCommand(fromTrialBalance bool) string {
	if fromTrialBalance {
		return CommandCreateFinancialSnapshotFromTB
	}
	return CommandCreateFinancialSnapshot
}

// CreateFinancialSnapshotClaimed mints a DRAFT snapshot under the caller's Idempotency-Key (tracker ID-01).
func (s *PgStore) CreateFinancialSnapshotClaimed(ctx context.Context, snap *domain.FinancialSnapshot, fromTrialBalance bool, idempotencyKey, requestHash string) (bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	command := snapshotCommand(fromTrialBalance)
	return s.createWithClaim(ctx, idempotencyKey, command, requestHash, targetFinancialSnapshot, snap.SnapshotID,
		func(tx pgx.Tx) error { return s.insertFinancialSnapshot(ctx, tx, tenantID, snap) },
		func(tx pgx.Tx, id string) error { return loadFinancialSnapshot(ctx, tx, tenantID, id, snap) })
}

// ReplayFinancialSnapshot answers a snapshot-create retry before anything is recompiled (the from-trial-balance create calls the ledger):
// the stored snapshot, nil for an unused key, or a conflict.
func (s *PgStore) ReplayFinancialSnapshot(ctx context.Context, fromTrialBalance bool, idempotencyKey, requestHash string) (*domain.FinancialSnapshot, error) {
	command := snapshotCommand(fromTrialBalance)
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.FinancialSnapshot
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claim, err := lookupCommandClaim(ctx, tx, tenantID, idempotencyKey)
		if err != nil || claim == nil {
			return err
		}
		if claim.Command != command || claim.RequestHash != requestHash {
			return fmt.Errorf("%w: key %q was used for %s", domain.ErrIdempotencyKeyConflict, idempotencyKey, claim.Command)
		}
		out = &domain.FinancialSnapshot{}
		return loadFinancialSnapshot(ctx, tx, tenantID, claim.TargetID, out)
	})
	return out, mapPgError(err)
}

func loadFinancialSnapshot(ctx context.Context, tx pgx.Tx, tenantID, id string, into *domain.FinancialSnapshot) error {
	snap, err := scanFinancialSnapshot(tx.QueryRow(ctx, `SELECT `+financialSnapshotColumns+` FROM financial_snapshots WHERE tenant_id = $1 AND snapshot_id = $2`, tenantID, id))
	if err != nil {
		return err
	}
	*into = *snap
	return nil
}

// insertFinancialSnapshot writes a DRAFT snapshot and, in the same transaction, ACC-16's FinancialSnapshotCreated
// (tracker PC-03f). A claimed create runs this only on the call that inserts; a replay loads the stored snapshot and
// publishes nothing.
func (s *PgStore) insertFinancialSnapshot(ctx context.Context, tx pgx.Tx, tenantID string, snap *domain.FinancialSnapshot) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO financial_snapshots (
			snapshot_id, tenant_id, legal_entity_id, purpose, content, source_references,
			has_unresolved_exceptions, status, created_at, created_by_principal_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`, snap.SnapshotID, tenantID, snap.LegalEntityID, snap.Purpose, snap.Content, snap.SourceReferences,
		snap.HasUnresolvedExceptions, snap.Status, snap.CreatedAt, snap.CreatedByPrincipalID); err != nil {
		return mapPgError(err)
	}
	return s.enqueueSnapshotEvent(ctx, tx, "created", tenantID, snap.LegalEntityID, snap.SnapshotID, snap.CreatedByPrincipalID, map[string]any{
		"snapshot_id":               snap.SnapshotID,
		"legal_entity_id":           snap.LegalEntityID,
		"purpose":                   snap.Purpose,
		"status":                    snap.Status,
		"source_references":         snap.SourceReferences,
		"has_unresolved_exceptions": snap.HasUnresolvedExceptions,
		"created_by_principal_id":   snap.CreatedByPrincipalID,
		"created_at":                snap.CreatedAt,
	})
}

// enqueueSnapshotEvent writes one ACC-16 snapshot fact (tracker PC-03f, ACC-16 "Events produced:
// FinancialSnapshotCreated; FinancialSnapshotSealed; FinancialSnapshotCertified; SnapshotIntegrityFailed") to the
// outbox inside tx, the transaction that made it true: com.zoikosuite.accounting.financial-snapshot.<fact>, one of
// created, sealed, certified and superseded, aggregate the snapshot, correlation id from the context. "superseded" is
// not in the spec's list; it is the state model's last transition, and the one a consumer relying on a certified
// snapshot must hear about (SPEC_DEVIATIONS B37). No event carries the signature: verification goes through
// VerifySnapshotIntegrity, which holds the key.
func (s *PgStore) enqueueSnapshotEvent(ctx context.Context, tx pgx.Tx, fact, tenantID, legalEntityID, snapshotID, actorID string, data map[string]any) error {
	return s.enqueueFact(ctx, tx, "financial-snapshot", fact, tenantID, legalEntityID, snapshotID, svcmiddleware.CorrelationIDFromContext(ctx), actorID, data)
}

func (s *PgStore) GetFinancialSnapshot(ctx context.Context, snapshotID string) (*domain.FinancialSnapshot, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var snap *domain.FinancialSnapshot
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+financialSnapshotColumns+` FROM financial_snapshots WHERE tenant_id = $1 AND snapshot_id = $2`, tenantID, snapshotID)
		var err error
		snap, err = scanFinancialSnapshot(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrFinancialSnapshotNotFound
		}
		return mapPgError(err)
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// SealFinancialSnapshot moves a DRAFT snapshot to SEALED and publishes FinancialSnapshotSealed in the same transaction
// (tracker PC-03f), only when the row moved: a second seal, a racing one or another tenant's finds no DRAFT row and
// publishes nothing. principalID is the sealer; the row has no column for it, so the event is where it is recorded.
func (s *PgStore) SealFinancialSnapshot(ctx context.Context, snapshotID, contentHash, signature, signingKeyID, principalID string, at time.Time) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var legalEntityID, purpose, storedHash, keyID string
		err := tx.QueryRow(ctx, `
			UPDATE financial_snapshots SET status = $1, content_hash = $2, signature = $3, sealed_at = $4, signing_key_id = NULLIF($7, '')
			WHERE tenant_id = $8 AND snapshot_id = $5 AND status = $6
			RETURNING legal_entity_id, purpose, content_hash, COALESCE(signing_key_id, '')
		`, domain.SnapshotStatusSealed, contentHash, signature, at, snapshotID, domain.SnapshotStatusDraft, signingKeyID, tenantOf(ctx)).
			Scan(&legalEntityID, &purpose, &storedHash, &keyID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidSnapshotTransition
		}
		if err != nil {
			return mapPgError(err)
		}
		return s.enqueueSnapshotEvent(ctx, tx, "sealed", tenantID, legalEntityID, snapshotID, principalID, map[string]any{
			"snapshot_id":            snapshotID,
			"legal_entity_id":        legalEntityID,
			"purpose":                purpose,
			"content_hash":           storedHash,
			"signing_key_id":         keyID,
			"sealed_by_principal_id": principalID,
			"sealed_at":              at,
		})
	})
}

// CertifyFinancialSnapshot moves a SEALED snapshot to CERTIFIED and publishes FinancialSnapshotCertified in the same
// transaction (tracker PC-03f), only when the row moved. The content hash is the sealed one, read back from the row, so
// a consumer can tie the certification to the content it covers.
func (s *PgStore) CertifyFinancialSnapshot(ctx context.Context, snapshotID, principalID, reason string, at time.Time) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var legalEntityID, purpose, contentHash string
		err := tx.QueryRow(ctx, `
			UPDATE financial_snapshots SET status = $1, certified_at = $2, certified_by_principal_id = $3, certification_reason = $4
			WHERE tenant_id = $7 AND snapshot_id = $5 AND status = $6
			RETURNING legal_entity_id, purpose, COALESCE(content_hash, '')
		`, domain.SnapshotStatusCertified, at, principalID, reason, snapshotID, domain.SnapshotStatusSealed, tenantOf(ctx)).
			Scan(&legalEntityID, &purpose, &contentHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidSnapshotTransition
		}
		if err != nil {
			return mapPgError(err)
		}
		return s.enqueueSnapshotEvent(ctx, tx, "certified", tenantID, legalEntityID, snapshotID, principalID, map[string]any{
			"snapshot_id":               snapshotID,
			"legal_entity_id":           legalEntityID,
			"purpose":                   purpose,
			"content_hash":              contentHash,
			"certification_reason":      reason,
			"certified_by_principal_id": principalID,
			"certified_at":              at,
		})
	})
}

// SupersedeFinancialSnapshotClaimed replaces a SEALED or CERTIFIED snapshot with next, a new DRAFT, under the
// caller's Idempotency-Key (tracker PC-03h). In ONE transaction it locks the prior, inserts next (publishing created),
// marks the prior SUPERSEDED pointing at next (publishing superseded) and claims the key for next. So a refused or
// failed supersession leaves no replacement behind, two racing supersessions of one snapshot leave one replacement
// (the second waits on the lock, then finds the prior SUPERSEDED), and a retry under the same key returns the first
// replacement. The supersession chain is this table's own linked list, never an overwrite of the prior's content.
// next must belong to the prior's legal entity. requestHash must fold in priorID (the handler does).
//
// The same request sent twice at once: both find no claim, and the second waits on the prior's lock. When it gets the
// lock the prior is SUPERSEDED, but by this very key, whose claim is now committed and visible (READ COMMITTED): that
// is a retry, so the attempt is rolled back and run again, and the second run replays instead of answering 422.
func (s *PgStore) SupersedeFinancialSnapshotClaimed(ctx context.Context, priorID string, next *domain.FinancialSnapshot, principalID, idempotencyKey, requestHash string, at time.Time) (bool, error) {
	replay, err := s.supersedeFinancialSnapshotOnce(ctx, priorID, next, principalID, idempotencyKey, requestHash, at)
	if errors.Is(err, errSupersedeRacedItsRetry) {
		replay, err = s.supersedeFinancialSnapshotOnce(ctx, priorID, next, principalID, idempotencyKey, requestHash, at)
	}
	return replay, err
}

// errSupersedeRacedItsRetry: the prior was superseded, while this attempt waited for it, by a request under the same key.
var errSupersedeRacedItsRetry = errors.New("snapshot superseded concurrently under the same idempotency key")

func (s *PgStore) supersedeFinancialSnapshotOnce(ctx context.Context, priorID string, next *domain.FinancialSnapshot, principalID, idempotencyKey, requestHash string, at time.Time) (bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	return s.createWithClaim(ctx, idempotencyKey, CommandSupersedeFinancialSnapshot, requestHash, targetFinancialSnapshot, next.SnapshotID,
		func(tx pgx.Tx) error {
			var fromStatus, legalEntityID, purpose string
			err := tx.QueryRow(ctx, `
				SELECT status, legal_entity_id, purpose FROM financial_snapshots
				WHERE tenant_id = $1 AND snapshot_id = $2 FOR UPDATE`, tenantID, priorID).Scan(&fromStatus, &legalEntityID, &purpose)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrFinancialSnapshotNotFound
			}
			if err != nil {
				return err
			}
			if fromStatus == domain.SnapshotStatusSuperseded {
				if claim, err := lookupCommandClaim(ctx, tx, tenantID, idempotencyKey); err != nil {
					return err
				} else if claim != nil {
					return errSupersedeRacedItsRetry
				}
			}
			if (fromStatus != domain.SnapshotStatusSealed && fromStatus != domain.SnapshotStatusCertified) || next.LegalEntityID != legalEntityID {
				return domain.ErrInvalidSnapshotTransition
			}
			if err := s.insertFinancialSnapshot(ctx, tx, tenantID, next); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
				UPDATE financial_snapshots SET status = $1, superseded_by_snapshot_id = $2, superseded_at = $3
				WHERE tenant_id = $4 AND snapshot_id = $5 AND status = $6
			`, domain.SnapshotStatusSuperseded, next.SnapshotID, at, tenantID, priorID, fromStatus)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 { // unreachable while the row is locked above; kept so the guard never depends on it
				return domain.ErrInvalidSnapshotTransition
			}
			return s.enqueueSnapshotEvent(ctx, tx, "superseded", tenantID, legalEntityID, priorID, principalID, map[string]any{
				"snapshot_id":                priorID,
				"legal_entity_id":            legalEntityID,
				"purpose":                    purpose,
				"previous_status":            fromStatus,
				"superseded_by_snapshot_id":  next.SnapshotID,
				"superseded_by_principal_id": principalID,
				"superseded_at":              at,
			})
		},
		func(tx pgx.Tx, id string) error { return loadFinancialSnapshot(ctx, tx, tenantID, id, next) })
}

func (s *PgStore) ListSnapshotSupersession(ctx context.Context, legalEntityID, purpose string) ([]domain.FinancialSnapshot, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.FinancialSnapshot
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+financialSnapshotColumns+` FROM financial_snapshots WHERE tenant_id = $1 AND legal_entity_id = $2 AND purpose = $3 ORDER BY created_at ASC`,
			tenantID, legalEntityID, purpose)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			snap, err := scanFinancialSnapshot(rows)
			if err != nil {
				return err
			}
			out = append(out, *snap)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RecordSnapshotIntegrityFailure enqueues ACC-16's SnapshotIntegrityFailed
// event to the transactional outbox. It deliberately changes nothing on the
// snapshot row: a failed verification is a security signal about the stored
// content, not a lifecycle transition (the spec's degradation rule is that
// external reporting cannot fall back to a live query, not that the row
// moves out of SEALED/CERTIFIED). Recording it in the outbox rather than
// only a log line means the signal survives a broker outage and log
// retention, and does not depend on the caller verifying again.
//
// The recomputed signature is never put in the event: it would be a valid
// HMAC over the tampered content, i.e. a ready-made forgery.
func (s *PgStore) RecordSnapshotIntegrityFailure(ctx context.Context, f *domain.SnapshotIntegrityFailure, correlationID, actorID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting.financial-snapshot.integrity-failed",
		Service:         "financial-close-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      f.CheckedAt,
		TenantID:        tenantID,
		LegalEntityID:   f.LegalEntityID,
		AggregateType:   "financial-snapshot",
		AggregateID:     f.SnapshotID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data: map[string]any{
			"snapshot_id":         f.SnapshotID,
			"legal_entity_id":     f.LegalEntityID,
			"purpose":             f.Purpose,
			"snapshot_status":     f.SnapshotStatus,
			"stored_content_hash": f.StoredContentHash,
			"recomputed_hash":     f.RecomputedHash,
			"hash_matched":        f.HashMatched,
			"signature_matched":   f.SignatureMatched,
			"checked_by":          actorID,
			"checked_at":          f.CheckedAt,
		},
	})
	if err != nil {
		return fmt.Errorf("build financial-snapshot.integrity-failed event: %w", err)
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if err := outbox.Enqueue(ctx, tx, env); err != nil {
			return fmt.Errorf("enqueue financial-snapshot.integrity-failed event: %w", err)
		}
		return nil
	})
}

// ── ACC-18 (Source-to-Report Traceability) ───────────────────────────────────────

// RecordLineageEdge inserts one permanent provenance edge. Idempotent on
// the migration's own UNIQUE(tenant_id, from_type, from_id, to_type,
// to_id) constraint — recording the same edge twice (e.g. a replayed
// posting call) is a harmless no-op, never a duplicate row.
func (s *PgStore) RecordLineageEdge(ctx context.Context, edge *domain.LineageEdge) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO lineage_edges (edge_id, tenant_id, legal_entity_id, from_type, from_id, to_type, to_id, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (tenant_id, from_type, from_id, to_type, to_id) DO NOTHING
		`, edge.EdgeID, tenantID, edge.LegalEntityID, edge.FromType, edge.FromID, edge.ToType, edge.ToID, edge.RecordedAt)
		return mapPgError(err)
	})
}

func (s *PgStore) ListLineageEdgesTo(ctx context.Context, toType, toID string) ([]domain.LineageEdge, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.LineageEdge
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT edge_id, tenant_id, legal_entity_id, from_type, from_id, to_type, to_id, recorded_at
			FROM lineage_edges WHERE tenant_id = $1 AND to_type = $2 AND to_id = $3 ORDER BY recorded_at
		`, tenantID, toType, toID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.LineageEdge
			if err := rows.Scan(&e.EdgeID, &e.TenantID, &e.LegalEntityID, &e.FromType, &e.FromID, &e.ToType, &e.ToID, &e.RecordedAt); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListLineageEdgesToAsOf is GetLineageAsOf's own read — the same
// authoritative source as ListLineageEdgesTo, restricted to edges
// recorded at or before asOf. lineage_edges is append-only, so
// "recorded_at <= asOf" is a real, stable point-in-time view: an edge
// recorded later can never retroactively appear in an earlier snapshot.
func (s *PgStore) ListLineageEdgesToAsOf(ctx context.Context, toType, toID string, asOf time.Time) ([]domain.LineageEdge, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.LineageEdge
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT edge_id, tenant_id, legal_entity_id, from_type, from_id, to_type, to_id, recorded_at
			FROM lineage_edges WHERE tenant_id = $1 AND to_type = $2 AND to_id = $3 AND recorded_at <= $4 ORDER BY recorded_at
		`, tenantID, toType, toID, asOf)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.LineageEdge
			if err := rows.Scan(&e.EdgeID, &e.TenantID, &e.LegalEntityID, &e.FromType, &e.FromID, &e.ToType, &e.ToID, &e.RecordedAt); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CreateTracePathVerification inserts a permanent record of one
// VerifyTracePath check — see migration 000014's doc comment.
func (s *PgStore) CreateTracePathVerification(ctx context.Context, v *domain.TracePathVerification) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error { return s.insertTracePathVerification(ctx, tx, tenantID, v) })
}

// CreateTracePathVerificationClaimed records a verification under the caller's Idempotency-Key (tracker ID-01): a retry with the same
// key and request returns the first verification (its verdict and time) and records nothing new.
func (s *PgStore) CreateTracePathVerificationClaimed(ctx context.Context, v *domain.TracePathVerification, idempotencyKey, requestHash string) (bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	return s.createWithClaim(ctx, idempotencyKey, CommandVerifyTracePath, requestHash, targetTraceVerification, v.VerificationID,
		func(tx pgx.Tx) error { return s.insertTracePathVerification(ctx, tx, tenantID, v) },
		func(tx pgx.Tx, id string) error {
			return tx.QueryRow(ctx, `SELECT verification_id::text, tenant_id, legal_entity_id, from_type, from_id, to_type, to_id, verified,
					verified_at, verified_by_principal_id
				FROM lineage_trace_verifications WHERE tenant_id = $1 AND verification_id = $2`, tenantID, id).
				Scan(&v.VerificationID, &v.TenantID, &v.LegalEntityID, &v.FromType, &v.FromID, &v.ToType, &v.ToID, &v.Verified,
					&v.VerifiedAt, &v.VerifiedByPrincipalID)
		})
}

// insertTracePathVerification records one verification and, when the path was not found, ACC-18's
// LineageVerificationFailed (tracker PC-03g) in the same transaction: com.zoikosuite.accounting.lineage-verification.failed,
// aggregate the verification. A claimed verification runs this only on its first use; a replay publishes nothing.
func (s *PgStore) insertTracePathVerification(ctx context.Context, tx pgx.Tx, tenantID string, v *domain.TracePathVerification) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO lineage_trace_verifications (
			verification_id, tenant_id, legal_entity_id, from_type, from_id, to_type, to_id,
			verified, verified_at, verified_by_principal_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`, v.VerificationID, tenantID, v.LegalEntityID, v.FromType, v.FromID, v.ToType, v.ToID,
		v.Verified, v.VerifiedAt, v.VerifiedByPrincipalID); err != nil {
		return mapPgError(err)
	}
	if v.Verified {
		return nil
	}
	return s.enqueueFact(ctx, tx, "lineage-verification", "failed", tenantID, v.LegalEntityID, v.VerificationID,
		svcmiddleware.CorrelationIDFromContext(ctx), v.VerifiedByPrincipalID, map[string]any{
			"verification_id":          v.VerificationID,
			"legal_entity_id":          v.LegalEntityID,
			"from_type":                v.FromType,
			"from_id":                  v.FromID,
			"to_type":                  v.ToType,
			"to_id":                    v.ToID,
			"verified_by_principal_id": v.VerifiedByPrincipalID,
			"verified_at":              v.VerifiedAt,
		})
}

// CreateQuarantinedLineageGap inserts a permanent record of one
// QuarantineBrokenLineage decision. Idempotent on the migration's own
// UNIQUE(tenant_id, from_type, from_id, to_type, to_id) constraint — a
// repeated quarantine of the same gap is a no-op, not a duplicate.
func (s *PgStore) CreateQuarantinedLineageGap(ctx context.Context, g *domain.QuarantinedLineageGap) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO lineage_quarantined_gaps (
				quarantine_id, tenant_id, legal_entity_id, from_type, from_id, to_type, to_id,
				reason, quarantined_at, quarantined_by_principal_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (tenant_id, from_type, from_id, to_type, to_id) DO NOTHING
		`, g.QuarantineID, tenantID, g.LegalEntityID, g.FromType, g.FromID, g.ToType, g.ToID,
			g.Reason, g.QuarantinedAt, g.QuarantinedByPrincipalID)
		return mapPgError(err)
	})
}

// ListQuarantinedLineageGaps is buildCompletenessReport's own filter
// source — a gap named here is excluded from LineageCompletenessReport's
// Gaps (but counted in QuarantinedCount), never silently dropped.
func (s *PgStore) ListQuarantinedLineageGaps(ctx context.Context, legalEntityID string) ([]domain.QuarantinedLineageGap, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.QuarantinedLineageGap
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT quarantine_id, tenant_id, legal_entity_id, from_type, from_id, to_type, to_id,
			       reason, quarantined_at, quarantined_by_principal_id
			FROM lineage_quarantined_gaps WHERE tenant_id = $1 AND legal_entity_id = $2
		`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var g domain.QuarantinedLineageGap
			if err := rows.Scan(&g.QuarantineID, &g.TenantID, &g.LegalEntityID, &g.FromType, &g.FromID, &g.ToType, &g.ToID,
				&g.Reason, &g.QuarantinedAt, &g.QuarantinedByPrincipalID); err != nil {
				return err
			}
			out = append(out, g)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListPostedJournalRefs is the authoritative source of "which journals
// SHOULD have a recorded lineage edge" — drawn directly from every
// already-built ACC capability's own posted records, a real UNION across
// their tables, never a guess. Used by VerifyLineageCompleteness and
// RebuildLineageProjection.
func (s *PgStore) ListPostedJournalRefs(ctx context.Context, legalEntityID string) ([]domain.PostedJournalRef, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.PostedJournalRef
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, postedJournalRefsSQL, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ref domain.PostedJournalRef
			if err := rows.Scan(&ref.FromType, &ref.FromID, &ref.JournalID); err != nil {
				return err
			}
			out = append(out, ref)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// postedJournalRefsSQL is ListPostedJournalRefs' population as a reusable
// CTE body ($1 tenant, $2 legal entity). A QUARANTINED migration batch with a
// journal_id failed its post-posting source-to-target reconciliation: the
// journal is on the ledger, so it still needs its lineage edge. A batch
// quarantined at validation never posted and has none.
const postedJournalRefsSQL = `
	SELECT 'accrual_recognition' AS from_type, ari.recognition_instance_id::text AS from_id, ari.journal_id
	FROM accrual_recognition_instances ari
	JOIN accrual_schedules sch ON sch.schedule_id = ari.schedule_id
	WHERE ari.tenant_id = $1 AND sch.legal_entity_id = $2

	UNION ALL

	SELECT 'prepayment_recognition', pri.recognition_instance_id::text, pri.journal_id
	FROM prepayment_recognition_instances pri
	JOIN prepayment_schedules psch ON psch.schedule_id = pri.schedule_id
	WHERE pri.tenant_id = $1 AND psch.legal_entity_id = $2

	UNION ALL

	SELECT 'allocation_run', run_id::text, journal_id
	FROM allocation_runs
	WHERE tenant_id = $1 AND legal_entity_id = $2 AND status = 'POSTED' AND journal_id IS NOT NULL

	UNION ALL

	SELECT 'fx_revaluation_run', run_id::text, journal_id
	FROM fx_revaluation_runs
	WHERE tenant_id = $1 AND legal_entity_id = $2 AND status = 'POSTED' AND journal_id IS NOT NULL AND journal_id != ''

	UNION ALL

	SELECT 'migration_batch', batch_id::text, journal_id
	FROM migration_batches
	WHERE tenant_id = $1 AND legal_entity_id = $2 AND journal_id IS NOT NULL
	  AND status IN ('POSTED', 'RECONCILED', 'CERTIFIED', 'QUARANTINED')`

// ListPostedJournalLineage classifies every posted journal ref of the legal
// entity against the lineage index in ONE statement: whether its edge is
// recorded, and whether its absence was quarantined. It replaces one
// ListLineageEdgesTo round trip per posted journal, which made
// VerifyLineageCompleteness and RebuildLineageProjection O(journals) queries
// for an entity — at close, every recognition, allocation, revaluation and
// migration journal of the entity's history. Both probes are index lookups
// (idx_lineage_edges_to, and lineage_quarantined_gaps' unique key).
func (s *PgStore) ListPostedJournalLineage(ctx context.Context, legalEntityID string) ([]domain.PostedJournalLineage, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.PostedJournalLineage
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH refs AS (`+postedJournalRefsSQL+`)
			SELECT r.from_type, r.from_id, r.journal_id,
			       EXISTS (SELECT 1 FROM lineage_edges e
			                WHERE e.tenant_id = $1 AND e.to_type = 'journal' AND e.to_id = r.journal_id
			                  AND e.from_type = r.from_type AND e.from_id = r.from_id) AS has_edge,
			       EXISTS (SELECT 1 FROM lineage_quarantined_gaps q
			                WHERE q.tenant_id = $1 AND q.legal_entity_id = $2
			                  AND q.from_type = r.from_type AND q.from_id = r.from_id
			                  AND q.to_type = 'journal' AND q.to_id = r.journal_id) AS quarantined
			FROM refs r
			ORDER BY r.from_type, r.from_id
		`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l domain.PostedJournalLineage
			if err := rows.Scan(&l.FromType, &l.FromID, &l.JournalID, &l.HasEdge, &l.Quarantined); err != nil {
				return err
			}
			out = append(out, l)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) GetLineageProjectionStatus(ctx context.Context, legalEntityID string) (*domain.LineageProjectionStatus, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var st *domain.LineageProjectionStatus
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT tenant_id, legal_entity_id, status, degraded_reason, last_rebuilt_at FROM lineage_projection_status WHERE tenant_id = $1 AND legal_entity_id = $2`, tenantID, legalEntityID)
		var s domain.LineageProjectionStatus
		if err := row.Scan(&s.TenantID, &s.LegalEntityID, &s.Status, &s.DegradedReason, &s.LastRebuiltAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// No row yet is a real, honest CURRENT — a legal entity
				// with no lineage-bearing activity at all has nothing
				// to be behind on.
				st = &domain.LineageProjectionStatus{TenantID: tenantID, LegalEntityID: legalEntityID, Status: domain.LineageProjectionCurrent}
				return nil
			}
			return mapPgError(err)
		}
		st = &s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return st, nil
}

// CompleteLineageRebuild records the end of one RebuildLineageProjection (tracker PC-03g, ACC-18 "Events produced:
// LineageProjectionRebuilt; LineageGapDetected; LineageVerificationFailed") in one transaction: the projection's status
// and rebuild time; com.zoikosuite.accounting.lineage-projection.gap-detected for each gap (found by the first scan or
// still open after it) that lineage_gap_detections (migration 000033) has not recorded before, so a gap is reported
// once across rebuilds, concurrent ones included; and lineage-projection.rebuilt with what the rebuild found and left.
// Aggregate: the projection, keyed by legal entity. A found gap counts as repaired only when the second scan saw it closed
// and its edge is recorded: a gap quarantined while the rebuild ran also leaves the second scan, and it was accepted, not
// repaired.
func (s *PgStore) CompleteLineageRebuild(ctx context.Context, res *domain.LineageRebuildResult, principalID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	remaining := make(map[domain.PostedJournalRef]bool, len(res.Remaining))
	for _, g := range res.Remaining {
		remaining[g] = true
	}
	var gaps []domain.PostedJournalRef
	seen := make(map[domain.PostedJournalRef]bool, len(res.Found)+len(res.Remaining))
	for _, g := range append(append([]domain.PostedJournalRef{}, res.Found...), res.Remaining...) {
		if !seen[g] {
			seen[g] = true
			gaps = append(gaps, g)
		}
	}
	// One order for every rebuild, so concurrent rebuilds take the detection rows' locks in the same order.
	sort.Slice(gaps, func(i, j int) bool {
		a, b := gaps[i], gaps[j]
		if a.FromType != b.FromType {
			return a.FromType < b.FromType
		}
		if a.FromID != b.FromID {
			return a.FromID < b.FromID
		}
		return a.JournalID < b.JournalID
	})
	// gaps is Found and Remaining together, so a gap not still remaining was found and then closed.
	var closed []domain.PostedJournalRef
	for _, g := range gaps {
		if !remaining[g] {
			closed = append(closed, g)
		}
	}
	correlationID := svcmiddleware.CorrelationIDFromContext(ctx)
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO lineage_projection_status (tenant_id, legal_entity_id, status, degraded_reason, last_rebuilt_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (tenant_id, legal_entity_id) DO UPDATE SET
				status = EXCLUDED.status, degraded_reason = EXCLUDED.degraded_reason, last_rebuilt_at = EXCLUDED.last_rebuilt_at
		`, tenantID, res.LegalEntityID, res.Status, res.DegradedReason, res.RebuiltAt); err != nil {
			return mapPgError(err)
		}
		repaired := make(map[domain.PostedJournalRef]bool, len(closed))
		if len(closed) > 0 {
			// The same edge probe as ListPostedJournalLineage's has_edge.
			fromTypes, fromIDs, journalIDs := refColumns(closed)
			rows, err := tx.Query(ctx, `
				SELECT g.from_type, g.from_id, g.journal_id
				FROM unnest($2::text[], $3::text[], $4::text[]) AS g(from_type, from_id, journal_id)
				WHERE EXISTS (SELECT 1 FROM lineage_edges e
				              WHERE e.tenant_id = $1 AND e.to_type = 'journal' AND e.to_id = g.journal_id
				                AND e.from_type = g.from_type AND e.from_id = g.from_id)
			`, tenantID, fromTypes, fromIDs, journalIDs)
			if err != nil {
				return mapPgError(err)
			}
			edged, err := scanRefs(rows)
			if err != nil {
				return err
			}
			for _, g := range edged {
				repaired[g] = true
			}
		}
		if len(gaps) > 0 {
			fromTypes, fromIDs, journalIDs := refColumns(gaps)
			rows, err := tx.Query(ctx, `
				INSERT INTO lineage_gap_detections (tenant_id, legal_entity_id, from_type, from_id, journal_id, detected_at, detected_by_principal_id)
				SELECT $1, $2, g.from_type, g.from_id, g.journal_id, $6, $7
				FROM unnest($3::text[], $4::text[], $5::text[]) AS g(from_type, from_id, journal_id)
				ON CONFLICT (tenant_id, from_type, from_id, journal_id) DO NOTHING
				RETURNING from_type, from_id, journal_id
			`, tenantID, res.LegalEntityID, fromTypes, fromIDs, journalIDs, res.RebuiltAt, principalID)
			if err != nil {
				return mapPgError(err)
			}
			fresh, err := scanRefs(rows)
			if err != nil {
				return err
			}
			for _, g := range fresh {
				if err := s.enqueueFact(ctx, tx, "lineage-projection", "gap-detected", tenantID, res.LegalEntityID, res.LegalEntityID, correlationID, principalID, map[string]any{
					"legal_entity_id":          res.LegalEntityID,
					"from_type":                g.FromType,
					"from_id":                  g.FromID,
					"journal_id":               g.JournalID,
					"repaired":                 repaired[g],
					"detected_by_principal_id": principalID,
					"detected_at":              res.RebuiltAt,
				}); err != nil {
					return err
				}
			}
		}
		degradedReason := ""
		if res.DegradedReason != nil {
			degradedReason = *res.DegradedReason
		}
		return s.enqueueFact(ctx, tx, "lineage-projection", "rebuilt", tenantID, res.LegalEntityID, res.LegalEntityID, correlationID, principalID, map[string]any{
			"legal_entity_id":         res.LegalEntityID,
			"status":                  res.Status,
			"degraded_reason":         degradedReason,
			"checked_count":           res.CheckedCount,
			"gaps_found":              len(res.Found),
			"edges_recorded":          len(repaired),
			"remaining_gaps":          len(res.Remaining),
			"quarantined_count":       res.QuarantinedCount,
			"rebuilt_by_principal_id": principalID,
			"rebuilt_at":              res.RebuiltAt,
		})
	})
}

// refColumns splits refs into the three parallel arrays an unnest(from_type, from_id, journal_id) takes.
func refColumns(refs []domain.PostedJournalRef) (fromTypes, fromIDs, journalIDs []string) {
	fromTypes, fromIDs, journalIDs = make([]string, len(refs)), make([]string, len(refs)), make([]string, len(refs))
	for i, g := range refs {
		fromTypes[i], fromIDs[i], journalIDs[i] = g.FromType, g.FromID, g.JournalID
	}
	return fromTypes, fromIDs, journalIDs
}

// scanRefs reads (from_type, from_id, journal_id) rows and closes them.
func scanRefs(rows pgx.Rows) ([]domain.PostedJournalRef, error) {
	defer rows.Close()
	var out []domain.PostedJournalRef
	for rows.Next() {
		var g domain.PostedJournalRef
		if err := rows.Scan(&g.FromType, &g.FromID, &g.JournalID); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *PgStore) UpsertLineageProjectionStatus(ctx context.Context, legalEntityID, status string, degradedReason *string, at *time.Time) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO lineage_projection_status (tenant_id, legal_entity_id, status, degraded_reason, last_rebuilt_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (tenant_id, legal_entity_id) DO UPDATE SET
				status = EXCLUDED.status,
				degraded_reason = EXCLUDED.degraded_reason,
				last_rebuilt_at = COALESCE(EXCLUDED.last_rebuilt_at, lineage_projection_status.last_rebuilt_at)
		`, tenantID, legalEntityID, status, degradedReason, at)
		return mapPgError(err)
	})
}

// ── Close requirements (ACC-14 checklist, migration 000016) ─────────────────

const closeRequirementColumns = `
	requirement_id::text, tenant_id, legal_entity_id, kind, COALESCE(subledger, ''),
	COALESCE(book_id, ''), COALESCE(bank_account_id, ''), reason, created_at,
	created_by_principal_id, removed_at, COALESCE(removed_by_principal_id, ''),
	COALESCE(removal_reason, '')`

func scanCloseRequirement(row pgx.Row) (*domain.CloseRequirement, error) {
	var cr domain.CloseRequirement
	if err := row.Scan(&cr.RequirementID, &cr.TenantID, &cr.LegalEntityID, &cr.Kind, &cr.Subledger,
		&cr.BookID, &cr.BankAccountID, &cr.Reason, &cr.CreatedAt, &cr.CreatedByPrincipalID,
		&cr.RemovedAt, &cr.RemovedByPrincipalID, &cr.RemovalReason); err != nil {
		return nil, err
	}
	return &cr, nil
}

// CreateCloseRequirement adds a checklist item. Adding one that is already
// active is a replay: cr is overwritten with the existing row and created is
// false.
func (s *PgStore) CreateCloseRequirement(ctx context.Context, cr *domain.CloseRequirement) (created bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO close_requirements (
				requirement_id, tenant_id, legal_entity_id, kind, subledger, book_id,
				bank_account_id, reason, created_at, created_by_principal_id
			) VALUES ($1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''), $8, $9, $10)
			ON CONFLICT (tenant_id, legal_entity_id, kind, (COALESCE(subledger, '')),
			             (COALESCE(book_id, '')), (COALESCE(bank_account_id, '')))
			WHERE removed_at IS NULL DO NOTHING`,
			cr.RequirementID, tenantID, cr.LegalEntityID, cr.Kind, cr.Subledger, cr.BookID,
			cr.BankAccountID, cr.Reason, cr.CreatedAt, cr.CreatedByPrincipalID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			created = true
			return nil
		}
		existing, err := scanCloseRequirement(tx.QueryRow(ctx, `SELECT `+closeRequirementColumns+`
			FROM close_requirements
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND kind = $3
			  AND COALESCE(subledger, '') = $4 AND COALESCE(book_id, '') = $5
			  AND COALESCE(bank_account_id, '') = $6 AND removed_at IS NULL`,
			tenantID, cr.LegalEntityID, cr.Kind, cr.Subledger, cr.BookID, cr.BankAccountID))
		if err != nil {
			return err
		}
		*cr = *existing
		return nil
	})
	return created, err
}

// GetCloseRequirement returns one requirement, removed or not.
func (s *PgStore) GetCloseRequirement(ctx context.Context, requirementID string) (*domain.CloseRequirement, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.CloseRequirement
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		cr, err := scanCloseRequirement(tx.QueryRow(ctx, `SELECT `+closeRequirementColumns+`
			FROM close_requirements WHERE tenant_id = $1 AND requirement_id::text = $2`, tenantID, requirementID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrCloseRequirementNotFound
		}
		out = cr
		return err
	})
	return out, err
}

// ListCloseRequirements returns an entity's ACTIVE requirements, oldest first.
func (s *PgStore) ListCloseRequirements(ctx context.Context, legalEntityID string) ([]domain.CloseRequirement, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.CloseRequirement
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+closeRequirementColumns+`
			FROM close_requirements
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND removed_at IS NULL
			ORDER BY created_at, requirement_id`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			cr, err := scanCloseRequirement(rows)
			if err != nil {
				return err
			}
			out = append(out, *cr)
		}
		return rows.Err()
	})
	return out, err
}

// ListRemovedSubledgerControls returns an entity's removed SUBLEDGER_CONTROL requirements, latest removal first
// (tracker PC-02b: a close relies on a removal that has not been undone, and its certifier must not be the remover).
func (s *PgStore) ListRemovedSubledgerControls(ctx context.Context, legalEntityID string) ([]domain.CloseRequirement, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.CloseRequirement
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+closeRequirementColumns+`
			FROM close_requirements
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND kind = $3 AND removed_at IS NOT NULL
			ORDER BY removed_at DESC, requirement_id`, tenantID, legalEntityID, domain.CloseRequirementSubledgerControl)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			cr, err := scanCloseRequirement(rows)
			if err != nil {
				return err
			}
			out = append(out, *cr)
		}
		return rows.Err()
	})
	return out, err
}

// RemoveCloseRequirement stamps an active requirement removed. Never deletes:
// the row stays as evidence of what the checklist was and who changed it.
func (s *PgStore) RemoveCloseRequirement(ctx context.Context, requirementID, principalID, reason string, at time.Time) (*domain.CloseRequirement, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.CloseRequirement
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		cr, err := scanCloseRequirement(tx.QueryRow(ctx, `
			UPDATE close_requirements
			   SET removed_at = $3, removed_by_principal_id = $4, removal_reason = $5
			 WHERE tenant_id = $1 AND requirement_id::text = $2 AND removed_at IS NULL
			RETURNING `+closeRequirementColumns, tenantID, requirementID, at, principalID, reason))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrCloseRequirementNotFound
		}
		out = cr
		return err
	})
	return out, err
}

// ListCloseEvidence returns every evidence row for a period, oldest first: a
// period reopened and closed again has one per close, and each stays.
func (s *PgStore) ListCloseEvidence(ctx context.Context, fiscalPeriodID string) ([]domain.CloseEvidence, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out []domain.CloseEvidence
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT evidence_id::text, tenant_id, fiscal_period_id::text, trial_balance_hash, signature,
			       generated_at, COALESCE(reliance_manifest, ''), COALESCE(reliance_hash, ''),
			       COALESCE(reliance_signature, ''), COALESCE(signing_key_id, '')
			  FROM close_evidences
			 WHERE tenant_id = $1 AND fiscal_period_id::text = $2
			 ORDER BY generated_at, evidence_id`, tenantID, fiscalPeriodID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.CloseEvidence
			if err := rows.Scan(&e.EvidenceID, &e.TenantID, &e.FiscalPeriodID, &e.TrialBalanceHash, &e.Signature,
				&e.GeneratedAt, &e.RelianceManifest, &e.RelianceHash, &e.RelianceSignature, &e.SigningKeyID); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// ── Reopen requests and close history (migration 000018) ────────────────────

const reopenRequestColumns = `request_id::text, tenant_id, fiscal_period_id::text, requested_by_principal_id,
	reason, reopen_until, status, COALESCE(decided_by_principal_id, ''), decided_at,
	COALESCE(decision_reason, ''), created_at`

func scanReopenRequest(row pgx.Row) (*domain.ReopenRequest, error) {
	var r domain.ReopenRequest
	if err := row.Scan(&r.RequestID, &r.TenantID, &r.FiscalPeriodID, &r.RequestedByPrincipalID, &r.Reason,
		&r.ReopenUntil, &r.Status, &r.DecidedByPrincipalID, &r.DecidedAt, &r.DecisionReason, &r.CreatedAt); err != nil {
		return nil, err
	}
	return &r, nil
}

// CreateReopenRequest records a request to reopen a closed period. The
// period must be HARD_CLOSED or RECLOSED; at most one request per period may
// be pending. Enqueues a period.reopen_requested event to the outbox.
func (s *PgStore) CreateReopenRequest(ctx context.Context, req *domain.ReopenRequest, correlationID, actorID string) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error { return s.insertReopenRequest(ctx, tx, tenantID, req, correlationID, actorID) })
	return mapPgError(err)
}

// CreateReopenRequestClaimed records a reopen request under the caller's Idempotency-Key (tracker ID-01): a retry with the same key
// and request returns the request the first attempt created (whatever its status is now) instead of 409 reopen_request_pending.
func (s *PgStore) CreateReopenRequestClaimed(ctx context.Context, req *domain.ReopenRequest, correlationID, actorID, idempotencyKey, requestHash string) (bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	return s.createWithClaim(ctx, idempotencyKey, CommandRequestReopen, requestHash, targetReopenRequest, req.RequestID,
		func(tx pgx.Tx) error { return s.insertReopenRequest(ctx, tx, tenantID, req, correlationID, actorID) },
		func(tx pgx.Tx, id string) error { return loadReopenRequest(ctx, tx, tenantID, id, req) })
}

// ReplayReopenRequest answers a RequestReopen retry before the request is re-validated (its reopen window is judged against "now",
// so a late retry of an accepted request must not be refused): the stored request, nil for an unused key, or a conflict.
func (s *PgStore) ReplayReopenRequest(ctx context.Context, idempotencyKey, requestHash string) (*domain.ReopenRequest, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.ReopenRequest
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claim, err := lookupCommandClaim(ctx, tx, tenantID, idempotencyKey)
		if err != nil || claim == nil {
			return err
		}
		if claim.Command != CommandRequestReopen || claim.RequestHash != requestHash {
			return fmt.Errorf("%w: key %q was used for %s", domain.ErrIdempotencyKeyConflict, idempotencyKey, claim.Command)
		}
		out = &domain.ReopenRequest{}
		return loadReopenRequest(ctx, tx, tenantID, claim.TargetID, out)
	})
	return out, mapPgError(err)
}

func loadReopenRequest(ctx context.Context, tx pgx.Tx, tenantID, id string, into *domain.ReopenRequest) error {
	r, err := scanReopenRequest(tx.QueryRow(ctx, `SELECT `+reopenRequestColumns+`
		FROM period_reopen_requests WHERE tenant_id = $1 AND request_id::text = $2`, tenantID, id))
	if err != nil {
		return err
	}
	*into = *r
	return nil
}

func (s *PgStore) insertReopenRequest(ctx context.Context, tx pgx.Tx, tenantID string, req *domain.ReopenRequest, correlationID, actorID string) error {
	{
		var status, legalEntityID string
		err := tx.QueryRow(ctx, `SELECT close_status, legal_entity_id FROM fiscal_periods
			WHERE fiscal_period_id = $1 AND tenant_id = $2 FOR UPDATE`, req.FiscalPeriodID, tenantID).Scan(&status, &legalEntityID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrFiscalPeriodNotFound
		}
		if err != nil {
			return err
		}
		if status != domain.PeriodHardClosed && status != domain.PeriodReclosed {
			return domain.ErrInvalidPeriodTransition
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO period_reopen_requests (request_id, tenant_id, fiscal_period_id, requested_by_principal_id,
			    reason, reopen_until, status, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'PENDING', $7)`,
			req.RequestID, tenantID, req.FiscalPeriodID, req.RequestedByPrincipalID, req.Reason, req.ReopenUntil, req.CreatedAt)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return domain.ErrReopenRequestPending
		}
		if err != nil {
			return err
		}
		// Enqueue period.reopen_requested event.
		if err := s.enqueuePeriodEvent(ctx, tx, "reopen-requested", "period.reopen_requested", tenantID, legalEntityID, req.FiscalPeriodID, actorID, correlationID, map[string]any{
			"tenant_id":        tenantID,
			"legal_entity_id":  legalEntityID,
			"fiscal_period_id": req.FiscalPeriodID,
			"request_id":       req.RequestID,
			"reason":           req.Reason,
			"reopen_until":     req.ReopenUntil,
			"timestamp":        time.Now().UTC(),
		}); err != nil {
			return err
		}
		return nil
	}
}

// GetReopenRequest returns one request, decided or not.
func (s *PgStore) GetReopenRequest(ctx context.Context, requestID string) (*domain.ReopenRequest, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.ReopenRequest
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		r, err := scanReopenRequest(tx.QueryRow(ctx, `SELECT `+reopenRequestColumns+`
			FROM period_reopen_requests WHERE tenant_id = $1 AND request_id::text = $2`, tenantID, requestID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrReopenRequestNotFound
		}
		out = r
		return err
	})
	return out, err
}

// ApproveReopenRequest decides a pending request APPROVED and reopens its
// period until the requested time, atomically: the request is never approved
// without the period reopening, nor the period reopened without an approved
// request. The approver must differ from the requester (also a CHECK in the
// table). The window runs from approval, so a request approved late still
// ends when it said it would. Enqueues a period.reopened event to the outbox.
func (s *PgStore) ApproveReopenRequest(ctx context.Context, requestID, approverID, reason string, at time.Time, correlationID, actorID string) (*domain.ReopenRequest, *domain.FiscalPeriod, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, nil, domain.ErrIdentityMissing
	}
	var req *domain.ReopenRequest
	var fp *domain.FiscalPeriod
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		r, err := scanReopenRequest(tx.QueryRow(ctx, `SELECT `+reopenRequestColumns+`
			FROM period_reopen_requests WHERE tenant_id = $1 AND request_id::text = $2 FOR UPDATE`, tenantID, requestID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrReopenRequestNotFound
		}
		if err != nil {
			return err
		}
		if r.Status != domain.ReopenPending {
			return domain.ErrReopenRequestNotFound
		}
		if r.RequestedByPrincipalID == approverID {
			return domain.ErrReopenSelfApproval
		}
		if !r.ReopenUntil.After(at) {
			return domain.ErrReopenWindowInvalid
		}
		until := r.ReopenUntil
		approvedAt := at
		fp, err = s.applyPeriodTransition(ctx, tx, tenantID, r.FiscalPeriodID,
			[]string{domain.PeriodHardClosed, domain.PeriodReclosed}, domain.PeriodUpdate{
				To: domain.PeriodAuthorizedReopen, PrincipalID: approverID, Reason: r.Reason,
				ReopenRequestID: r.RequestID, At: at, ReopenedAt: &approvedAt, ReopenExpiresAt: &until,
			}, "reopened", "period.reopened", correlationID, actorID)
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE period_reopen_requests
			   SET status = 'APPROVED', decided_by_principal_id = $3, decided_at = $4, decision_reason = $5
			 WHERE tenant_id = $1 AND request_id::text = $2`, tenantID, requestID, approverID, at, reason); err != nil {
			return err
		}
		r.Status, r.DecidedByPrincipalID, r.DecidedAt, r.DecisionReason = domain.ReopenApproved, approverID, &approvedAt, reason
		req = r
		return nil
	})
	if err != nil {
		return nil, nil, mapPgError(err)
	}
	return req, fp, nil
}

// RejectReopenRequest decides a pending request REJECTED; the period is
// untouched. The decider must not be the requester, as for approval.
// Enqueues a period.reopen_rejected event to the outbox.
func (s *PgStore) RejectReopenRequest(ctx context.Context, requestID, deciderID, reason string, at time.Time, correlationID, actorID string) (*domain.ReopenRequest, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.ReopenRequest
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		r, err := scanReopenRequest(tx.QueryRow(ctx, `SELECT `+reopenRequestColumns+`
			FROM period_reopen_requests WHERE tenant_id = $1 AND request_id::text = $2 FOR UPDATE`, tenantID, requestID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrReopenRequestNotFound
		}
		if err != nil {
			return err
		}
		if r.Status != domain.ReopenPending {
			return domain.ErrReopenRequestNotFound
		}
		if r.RequestedByPrincipalID == deciderID {
			return domain.ErrReopenSelfApproval
		}
		// Fetch legal_entity_id from fiscal period for the event.
		var legalEntityID string
		if err := tx.QueryRow(ctx, `SELECT legal_entity_id FROM fiscal_periods
			WHERE fiscal_period_id = $1 AND tenant_id = $2`, r.FiscalPeriodID, tenantID).Scan(&legalEntityID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE period_reopen_requests
			   SET status = 'REJECTED', decided_by_principal_id = $3, decided_at = $4, decision_reason = $5
			 WHERE tenant_id = $1 AND request_id::text = $2`, tenantID, requestID, deciderID, at, reason); err != nil {
			return err
		}
		decidedAt := at
		r.Status, r.DecidedByPrincipalID, r.DecidedAt, r.DecisionReason = domain.ReopenRejected, deciderID, &decidedAt, reason
		out = r
		// Enqueue period.reopen_rejected event.
		if err := s.enqueuePeriodEvent(ctx, tx, "reopen-rejected", "period.reopen_rejected", tenantID, legalEntityID, r.FiscalPeriodID, actorID, correlationID, map[string]any{
			"tenant_id":        tenantID,
			"legal_entity_id":  legalEntityID,
			"fiscal_period_id": r.FiscalPeriodID,
			"request_id":       requestID,
			"reason":           reason,
			"timestamp":        time.Now().UTC(),
		}); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// GetCloseHistory returns a period's transitions and reopen requests, oldest first.
// GetLatestTransitionPrincipal answers who most recently moved fp into
// toState — the preparer A6 (SPEC_DEVIATIONS) needs the certifier to be
// independent of. Returns "" (no error) when no such transition is on
// record: a period that reached this state without ever going through the
// tracked transition path (pre-existing data, a direct seed) has no known
// preparer to compare against, so the independence check is a no-op rather
// than a hard refusal of every such period.
func (s *PgStore) GetLatestTransitionPrincipal(ctx context.Context, fiscalPeriodID, toState string) (string, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return "", domain.ErrIdentityMissing
	}
	var principalID string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT principal_id FROM period_state_transitions
			 WHERE tenant_id = $1 AND fiscal_period_id::text = $2 AND to_state = $3
			 ORDER BY occurred_at DESC, transition_id DESC LIMIT 1`, tenantID, fiscalPeriodID, toState).Scan(&principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return principalID, nil
}

// GetCurrentReopenRequester answers who requested the reopen behind fp's
// latest move into AUTHORIZED_REOPEN (tracker PC-02: that person cannot
// certify the reclose). Returns "" (no error) when the transition, its link
// to a request, or the request is not on record; the caller refuses then.
func (s *PgStore) GetCurrentReopenRequester(ctx context.Context, fiscalPeriodID string) (string, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return "", domain.ErrIdentityMissing
	}
	var requester string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(r.requested_by_principal_id, '')
			  FROM (SELECT reopen_request_id FROM period_state_transitions
			         WHERE tenant_id = $1 AND fiscal_period_id::text = $2 AND to_state = 'AUTHORIZED_REOPEN'
			         ORDER BY occurred_at DESC, transition_id DESC LIMIT 1) t
			  LEFT JOIN period_reopen_requests r
			    ON r.request_id = t.reopen_request_id AND r.tenant_id = $1 AND r.fiscal_period_id::text = $2`,
			tenantID, fiscalPeriodID).Scan(&requester)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return requester, nil
}

func (s *PgStore) GetCloseHistory(ctx context.Context, fiscalPeriodID string) (*domain.CloseHistory, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	h := &domain.CloseHistory{FiscalPeriodID: fiscalPeriodID, Transitions: []domain.PeriodTransition{}, ReopenRequests: []domain.ReopenRequest{}}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT transition_id::text, tenant_id, fiscal_period_id::text, from_state, to_state, principal_id,
			       reason, COALESCE(reopen_request_id::text, ''), occurred_at
			  FROM period_state_transitions
			 WHERE tenant_id = $1 AND fiscal_period_id::text = $2
			 ORDER BY occurred_at, transition_id`, tenantID, fiscalPeriodID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var t domain.PeriodTransition
			if err := rows.Scan(&t.TransitionID, &t.TenantID, &t.FiscalPeriodID, &t.FromState, &t.ToState,
				&t.PrincipalID, &t.Reason, &t.ReopenRequestID, &t.OccurredAt); err != nil {
				rows.Close()
				return err
			}
			h.Transitions = append(h.Transitions, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT `+reopenRequestColumns+`
			FROM period_reopen_requests WHERE tenant_id = $1 AND fiscal_period_id::text = $2
			ORDER BY created_at, request_id`, tenantID, fiscalPeriodID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanReopenRequest(rows)
			if err != nil {
				return err
			}
			h.ReopenRequests = append(h.ReopenRequests, *r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}
