// Package store implements payment-initiation-adapter-svc's persistence.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/middleware"
)

func isInvalidUUID(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "22P02"
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// unresolvedSourceReferenceIndex is migration 000007's partial unique index.
// Naming it here lets PrepareAttempt tell a concurrent duplicate
// source_reference (return the existing attempt) from a duplicate
// idempotency_key (same-or-another-tenant replay).
const unresolvedSourceReferenceIndex = "uq_payment_initiation_attempts_unresolved_source_reference"

// liveAuthorizedSubjectIndex (migration 000010, tracker PY-01): one live attempt per authorized
// payment — per (tenant, authorization source, authorization id, payee).
const liveAuthorizedSubjectIndex = "uq_payment_initiation_attempts_live_authorized_subject"

type nullString struct{ dest *string }

func (n *nullString) Scan(src interface{}) error {
	if src == nil {
		*n.dest = ""
		return nil
	}
	s, _ := src.(string)
	*n.dest = s
	return nil
}

// Store is the interface the handler depends on.
type Store interface {
	PrepareAttempt(ctx context.Context, tenantID string, req domain.PrepareAttemptRequest, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error)
	FindAttempt(ctx context.Context, attemptID string) (*domain.PaymentInitiationAttempt, error)
	FindByIdempotencyKey(ctx context.Context, idempotencyKey string) (*domain.PaymentInitiationAttempt, error)
	ListPaymentAttempts(ctx context.Context, f domain.ListPaymentAttemptsFilter) ([]domain.PaymentAttemptSummary, error)

	// BeginLegacySend is the compare-and-set that puts an attempt in flight on the default (non-engine) send path (tracker PY-02):
	// from (PREPARED, or PENDING_UNKNOWN for a retry) to SUBMITTING. Only its winner calls the provider.
	BeginLegacySend(ctx context.Context, attemptID string, from domain.AttemptStatus, principalID string) (*domain.PaymentInitiationAttempt, error)
	MarkSubmitted(ctx context.Context, attemptID, providerRequestID, responseRef, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error)
	MarkPendingUnknown(ctx context.Context, attemptID, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error)
	MarkRejected(ctx context.Context, attemptID, reason, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error)
	CancelAttempt(ctx context.Context, attemptID, principalID string) (*domain.PaymentInitiationAttempt, error)
	QuarantineAttempt(ctx context.Context, attemptID string, req domain.QuarantineRequest, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error)
	ResolveAmbiguous(ctx context.Context, attemptID string, req domain.ResolveAmbiguousRequest, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error)

	ListEvents(ctx context.Context, attemptID string) ([]domain.AttemptEvent, error)

	// QueryPaymentAttempts serves the FIN-CTRL-004 control population (see control_population.go).
	QueryPaymentAttempts(ctx context.Context, tenantID string, q domain.PaymentAttemptsQuery) (*domain.ControlPopulationPage, error)
}

type PgStore struct {
	pool        *pgxpool.Pool
	log         *zap.Logger
	eventRegion string
}

type Option func(*PgStore)

func WithEventRegion(region string) Option {
	return func(s *PgStore) { s.eventRegion = region }
}

func NewPgStore(pool *pgxpool.Pool, log *zap.Logger, opts ...Option) *PgStore {
	s := &PgStore{pool: pool, log: log}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *PgStore) withTenant(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", middleware.TenantFromContext(ctx)); err != nil {
		return fmt.Errorf("set_config app.tenant_id: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func nullableTenant(tenantID string) *string {
	if tenantID == "" {
		return nil
	}
	return &tenantID
}

func (s *PgStore) recordEvent(ctx context.Context, tx pgx.Tx, tenantID *string, attemptID, eventType, detail, actorPrincipalID string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO attempt_events (event_id, tenant_id, attempt_id, event_type, detail, actor_principal_id)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		uuid.New().String(), tenantID, attemptID, eventType, detail, actorPrincipalID,
	)
	return err
}

// enqueueEvent builds and enqueues one event inside the caller's own
// transaction — the entire point of the transactional outbox (ZS-EVENT-001
// §6): the event and the state change it reports commit atomically, or
// neither does. legacyType is the pre-standard event_type string existing
// consumers filter on; always pass it explicitly — envelope.New silently
// defaults it to the canonical type when empty, which would silently break
// any consumer still reading the old name.
func (s *PgStore) enqueueEvent(ctx context.Context, tx pgx.Tx, canonicalType, legacyType, aggregateType, aggregateID, tenantID, legalEntityID, actorID, correlationID string, data any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            canonicalType,
		LegacyType:      legacyType,
		Service:         "payment-initiation-adapter-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   aggregateType,
		AggregateID:     aggregateID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s event: %w", canonicalType, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue %s event: %w", canonicalType, err)
	}
	return nil
}

// attemptColumns selects amount as text, so the NUMERIC is read into a
// domain.Decimal exactly and never through a float (A6). attemptInsertColumns
// is the same list for an INSERT's column list, where a cast cannot appear.
const attemptColumns = `
	attempt_id, tenant_id, legal_entity_id, source_reference, authorization_fingerprint, authorization_id, authorization_source, payer_account_ref,
	payee_ref, amount::text, currency, execution_date, payment_reference, payer_account_verified, idempotency_key,
	status, provider_request_id, provider_response_ref, rejection_reason, quarantine_reason,
	ambiguous_resolution_note, submitted_at, resolved_at, created_by_principal_id, created_at, updated_at,
	resolution_evidence_ref, resolved_by_principal_id`

// attemptInsertColumns leaves out the PY-03 resolution columns
// (resolution_evidence_ref, resolved_by_principal_id): an attempt is never
// inserted resolved, and they default to the empty string.
const attemptInsertColumns = `
	attempt_id, tenant_id, legal_entity_id, source_reference, authorization_fingerprint, authorization_id, authorization_source, payer_account_ref,
	payee_ref, amount, currency, execution_date, payment_reference, payer_account_verified, idempotency_key,
	status, provider_request_id, provider_response_ref, rejection_reason, quarantine_reason,
	ambiguous_resolution_note, submitted_at, resolved_at, created_by_principal_id, created_at, updated_at`

func scanAttempt(row pgx.Row) (*domain.PaymentInitiationAttempt, error) {
	a := &domain.PaymentInitiationAttempt{}
	err := row.Scan(&a.AttemptID, &a.TenantID, &a.LegalEntityID, &a.SourceReference, &a.AuthorizationFingerprint,
		&nullString{&a.AuthorizationID}, &nullString{&a.AuthorizationSource},
		&a.PayerAccountRef, &a.PayeeRef, &a.Amount, &a.Currency, &a.ExecutionDate, &nullString{&a.PaymentReference},
		&a.PayerAccountVerified, &a.IdempotencyKey, &a.Status, &nullString{&a.ProviderRequestID},
		&nullString{&a.ProviderResponseRef}, &nullString{&a.RejectionReason}, &nullString{&a.QuarantineReason},
		&nullString{&a.AmbiguousResolutionNote}, &a.SubmittedAt, &a.ResolvedAt, &a.CreatedByPrincipalID,
		&a.CreatedAt, &a.UpdatedAt, &a.ResolutionEvidenceRef, &a.ResolvedByPrincipalID)
	if err != nil {
		return nil, err
	}
	return a, nil
}

// PrepareAttempt is the durable-before-network-call guarantee itself: this
// row commits before any code path is allowed to call the provider
// adapter — see internal/domain's package doc. Relies on the migration's
// unique index on idempotency_key to reject a duplicate.
func (s *PgStore) PrepareAttempt(ctx context.Context, tenantID string, req domain.PrepareAttemptRequest, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	// A6: NUMERIC(18,4) rounds an amount with more places instead of
	// refusing it, so an amount it cannot hold exactly never reaches it.
	// This is the same column-capacity check the handler already ran
	// before this store call — the per-currency precision rule
	// (domain.ValidateCurrencyPrecision) lives in the handler, which is
	// where the currency is resolved from currency-registry-svc; this is a
	// defense-in-depth re-check of the column's own ceiling only.
	if _, err := domain.ValidatePositiveAmount(req.Amount); err != nil {
		return nil, err
	}
	id := uuid.New().String()
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		// Invariant #16: a source_reference with an attempt still unresolved
		// OR already submitted must not get a second one, even under a
		// brand-new idempotency_key — that's the scenario the unique index
		// on idempotency_key alone doesn't catch. SUBMITTED is included
		// deliberately: this service never transitions an attempt OUT of
		// SUBMITTED (finality tracking is BNK-07/payment-status-svc's own
		// concern), so from the money-movement-safety angle this invariant
		// protects, SUBMITTED means "a payment for this source_reference
		// was already sent to the provider" — permanently, as far as this
		// service knows — and a second send for the same instruction must
		// never happen regardless of whether the first later settles or
		// fails downstream. A genuine retry after a real failure mints a
		// NEW source_reference (a new instruction), the same way a
		// caller-side retry already gets a new idempotency_key; it does
		// not reuse the exhausted one. Only checked when the caller
		// actually supplied a source_reference; an empty one has nothing
		// to dedupe against.
		if req.SourceReference != "" {
			existing, err := scanAttempt(tx.QueryRow(ctx, `
				SELECT `+attemptColumns+` FROM payment_initiation_attempts
				WHERE source_reference = $1 AND status IN ('PREPARED', 'SUBMITTING', 'PENDING_UNKNOWN', 'SUBMITTED')
				LIMIT 1
			`, req.SourceReference))
			if err == nil {
				a = existing
				return domain.ErrUnresolvedAttemptExists
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		// Tracker PY-01: one approval pays once. A second live attempt for the same authorized payment
		// under a new idempotency key AND a new source_reference passes both checks above, so the
		// authorized subject itself is checked too (and indexed, for concurrency: migration 000010).
		if req.AuthorizationSource != "" && req.AuthorizationID != "" {
			existing, err := liveAttemptForSubject(ctx, tx, tenantID, req)
			if err == nil {
				a = existing
				if existing.IdempotencyKey == req.IdempotencyKey {
					return domain.ErrDuplicateIdempotencyKey
				}
				return domain.ErrAuthorizedSubjectInFlight
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		inserted, err := scanAttempt(tx.QueryRow(ctx, `
			INSERT INTO payment_initiation_attempts (`+attemptInsertColumns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, 'PREPARED', '', '', '', '', '', NULL, NULL, $16, NOW(), NOW())
			RETURNING `+attemptColumns,
			id, nullableTenant(tenantID), req.LegalEntityID, req.SourceReference, req.AuthorizationFingerprint,
			req.AuthorizationID, req.AuthorizationSource,
			req.PayerAccountRef, req.PayeeRef, string(req.Amount), req.Currency, req.ExecutionDate, req.PaymentReference,
			req.PayerAccountVerified, req.IdempotencyKey, principalID,
		))
		if err != nil {
			return err
		}
		a = inserted
		if req.ProviderKey != "" {
			// bind the attempt to its provider, rail and connector in the same transaction as the row
			if _, err := tx.Exec(ctx, `UPDATE payment_initiation_attempts SET provider_key = $2, rail = $3, connector_id = $4 WHERE attempt_id = $1`,
				id, req.ProviderKey, req.Rail, req.ConnectorID); err != nil {
				return err
			}
		}
		if err := s.recordEvent(ctx, tx, a.TenantID, id, domain.EventInitiationPrepared, "", principalID); err != nil {
			return err
		}
		return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.prepared", "PAYMENT_INITIATION_PREPARED",
			"payment-initiation-attempt", id, tenantID, req.LegalEntityID, principalID, correlationID, a)
	})
	if errors.Is(err, domain.ErrUnresolvedAttemptExists) {
		return a, domain.ErrUnresolvedAttemptExists
	}
	if errors.Is(err, domain.ErrAuthorizedSubjectInFlight) || errors.Is(err, domain.ErrDuplicateIdempotencyKey) {
		return nil, err
	}
	if isUniqueViolation(err) && pgConstraint(err) == liveAuthorizedSubjectIndex {
		// Two concurrent prepares for one authorized payment under different keys: the loser lands
		// here. The same key is the idempotent replay the handler answers with the original.
		var winner *domain.PaymentInitiationAttempt
		findErr := s.withTenant(ctx, func(tx pgx.Tx) (e error) { winner, e = liveAttemptForSubject(ctx, tx, tenantID, req); return })
		if findErr == nil && winner.IdempotencyKey == req.IdempotencyKey {
			return nil, domain.ErrDuplicateIdempotencyKey
		}
		return nil, domain.ErrAuthorizedSubjectInFlight
	}
	if isUniqueViolation(err) {
		if pgConstraint(err) == unresolvedSourceReferenceIndex {
			// The pre-insert check and this insert are not atomic without the
			// index: two concurrent prepares for one source_reference can both
			// pass the check, and exactly one insert then loses here. Return
			// the winner, the same answer a sequential retry gets.
			existing, findErr := s.findUnresolvedBySourceReference(ctx, req.SourceReference)
			if findErr == nil {
				return existing, domain.ErrUnresolvedAttemptExists
			}
			s.log.Error("pg PrepareAttempt: lost source_reference race but could not find the winner", zap.Error(findErr))
			return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, findErr)
		}
		return nil, domain.ErrDuplicateIdempotencyKey
	}
	if err != nil {
		s.log.Error("pg PrepareAttempt failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

// liveAttemptForSubject finds the live attempt (the statuses uq_..._live_authorized_subject covers)
// that already pays req's authorized subject in this tenant.
func liveAttemptForSubject(ctx context.Context, tx pgx.Tx, tenantID string, req domain.PrepareAttemptRequest) (*domain.PaymentInitiationAttempt, error) {
	return scanAttempt(tx.QueryRow(ctx, `
		SELECT `+attemptColumns+` FROM payment_initiation_attempts
		WHERE COALESCE(tenant_id::text, '') = $1 AND authorization_source = $2 AND authorization_id = $3 AND payee_ref = $4
		  AND status IN ('PREPARED', 'SUBMITTING', 'PENDING_UNKNOWN', 'SUBMITTED')
		ORDER BY created_at LIMIT 1`,
		tenantID, req.AuthorizationSource, req.AuthorizationID, req.PayeeRef))
}

func (s *PgStore) FindAttempt(ctx context.Context, attemptID string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		// Explicit predicate, not RLS alone: a connection that owns the table
		// (the superuser this test/dev environment always connects as) bypasses
		// RLS entirely, FORCE notwithstanding — found via a real cross-tenant
		// leak in ListPaymentAttempts' own test, not assumed (SPEC_DEVIATIONS A11).
		// Mirrors tenant_isolation's own NULL-tenant legacy carve-out (migration
		// 000003) rather than silently narrowing it.
		a, err = scanAttempt(tx.QueryRow(ctx, `SELECT `+attemptColumns+` FROM payment_initiation_attempts
			WHERE attempt_id = $1 AND (tenant_id IS NULL OR tenant_id::text = NULLIF($2, ''))`,
			attemptID, middleware.TenantFromContext(ctx)))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrAttemptNotFound
	}
	if err != nil {
		s.log.Error("pg FindAttempt failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

func (s *PgStore) FindByIdempotencyKey(ctx context.Context, idempotencyKey string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		// Explicit predicate, not RLS alone (same reasoning as FindAttempt).
		// PrepareAttempt's own cross-tenant-duplicate detection (B4) depends
		// on this lookup genuinely not seeing another tenant's row — that
		// behavior is unchanged, now enforced twice instead of once.
		a, err = scanAttempt(tx.QueryRow(ctx, `SELECT `+attemptColumns+` FROM payment_initiation_attempts
			WHERE idempotency_key = $1 AND (tenant_id IS NULL OR tenant_id::text = NULLIF($2, ''))`,
			idempotencyKey, middleware.TenantFromContext(ctx)))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAttemptNotFound
	}
	if err != nil {
		s.log.Error("pg FindByIdempotencyKey failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

const attemptSummaryColumns = `
	attempt_id, legal_entity_id, source_reference, amount::text, currency,
	status, execution_date, created_by_principal_id, submitted_at, resolved_at, created_at, updated_at`

func scanAttemptSummary(row pgx.Row) (domain.PaymentAttemptSummary, error) {
	var s domain.PaymentAttemptSummary
	err := row.Scan(&s.AttemptID, &s.LegalEntityID, &s.SourceReference, &s.Amount, &s.Currency,
		&s.Status, &s.ExecutionDate, &s.CreatedByPrincipalID, &s.SubmittedAt, &s.ResolvedAt, &s.CreatedAt, &s.UpdatedAt)
	return s, err
}

// ListPaymentAttempts (SPEC_DEVIATIONS A1): keyset-paginated, not
// offset-paginated, over (created_at, attempt_id) DESC — attempt_id is a
// random (not time-ordered) UUID, so the cursor must carry both columns via
// a row-value comparison against the cursor row, not attempt_id alone.
func (s *PgStore) ListPaymentAttempts(ctx context.Context, f domain.ListPaymentAttemptsFilter) ([]domain.PaymentAttemptSummary, error) {
	if f.LegalEntityID == "" {
		// Never silently widen to "every entity" — see
		// domain.ListPaymentAttemptsFilter's doc comment. The handler
		// already refuses this before it reaches here; this is defense in
		// depth for any other in-process caller.
		return nil, nil
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	var out []domain.PaymentAttemptSummary
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		// Explicit tenant_id predicate, not RLS alone (same reasoning as
		// FindAttempt) — found via a real cross-tenant leak in this exact
		// query's own test, not assumed.
		rows, err := tx.Query(ctx, `
			SELECT `+attemptSummaryColumns+` FROM payment_initiation_attempts
			WHERE legal_entity_id = $1::uuid
			  AND (tenant_id IS NULL OR tenant_id::text = NULLIF($2, ''))
			  AND ($3 = '' OR status = $3)
			  AND ($4 = '' OR (created_at, attempt_id) < (
			        SELECT created_at, attempt_id FROM payment_initiation_attempts WHERE attempt_id = $4::uuid))
			ORDER BY created_at DESC, attempt_id DESC
			LIMIT $5`,
			f.LegalEntityID, middleware.TenantFromContext(ctx), f.Status, f.AfterID, f.Limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			summary, err := scanAttemptSummary(rows)
			if err != nil {
				return err
			}
			out = append(out, summary)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListPaymentAttempts failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// findUnresolvedBySourceReference returns the attempt that currently owns a
// source_reference under Invariant #16, in this tenant's scope.
func (s *PgStore) findUnresolvedBySourceReference(ctx context.Context, sourceReference string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(ctx, `
			SELECT `+attemptColumns+` FROM payment_initiation_attempts
			WHERE source_reference = $1 AND status IN ('PREPARED', 'SUBMITTING', 'PENDING_UNKNOWN', 'SUBMITTED')
			LIMIT 1
		`, sourceReference))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAttemptNotFound
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// attemptTenantString dereferences the nullable tenant for an event envelope.
func attemptTenantString(a *domain.PaymentInitiationAttempt) string {
	if a.TenantID == nil {
		return ""
	}
	return *a.TenantID
}

// addSubjectData adds what the payment's bank-statement line will be checked against (tracker PY-06):
// payment-status-svc keeps it so a BNK-04 transaction on an accepted statement can confirm or contradict
// the payment. amount is the exact column text, a JSON string, never a float. end_to_end_id is the
// reference sent to the provider as the end-to-end identification (the idempotency key, see
// providers.canonicalOf), the value a bank statement is expected to echo. payer_account_ref is the
// treasury-svc bank account id, the same id banking-connector-svc's statements carry.
func addSubjectData(d map[string]any, a *domain.PaymentInitiationAttempt) {
	d["amount"] = string(a.Amount)
	d["payer_account_ref"] = a.PayerAccountRef
	d["end_to_end_id"] = a.IdempotencyKey
}

// attemptEventData is the stable payload of the legacy-stub outcome events.
// The engine path has its own submittedData; both describe the attempt, not
// provider internals.
//
// source_reference is included because it is the one field a consumer in
// another service can correlate against: payment-status-svc's BNK-07 state
// (SPEC_DEVIATIONS A4/A5) is keyed by (tenant_id, source_reference), the
// caller's own instruction reference, set independently of this attempt's
// own attempt_id/idempotency_key. Without it here, PAYMENT_SUBMITTED and
// PAYMENT_SUBMISSION_AMBIGUOUS could never be matched to the row they are
// about.
func attemptEventData(a *domain.PaymentInitiationAttempt, extra map[string]any) map[string]any {
	d := map[string]any{
		"attempt_id": a.AttemptID, "status": a.Status, "idempotency_key": a.IdempotencyKey, "currency": a.Currency,
		"source_reference": a.SourceReference,
	}
	addSubjectData(d, a)
	for k, v := range extra {
		d[k] = v
	}
	return d
}

// BeginLegacySend: see Store. It records PROVIDER_SEND_STARTED with the attempt, in the same transaction. A row that is not in
// from (another caller won, or it already finished) answers ErrInvalidTransition and nothing changes. A process that dies after
// this, before recording the outcome, leaves the attempt SUBMITTING with in_flight_since set: the sweeper moves it to
// PENDING_UNKNOWN later and nothing resends it blindly.
func (s *PgStore) BeginLegacySend(ctx context.Context, attemptID string, from domain.AttemptStatus, principalID string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(ctx, `
			UPDATE payment_initiation_attempts SET status = 'SUBMITTING', in_flight_since = NOW(), sent_at = NOW(),
				send_count = send_count + 1, updated_at = NOW()
			WHERE attempt_id = $1 AND status = $2 AND status IN ('PREPARED', 'PENDING_UNKNOWN')
			RETURNING `+attemptColumns, attemptID, string(from)))
		if err != nil {
			return err
		}
		return s.recordEvent(ctx, tx, a.TenantID, attemptID, "PROVIDER_SEND_STARTED", "send via the default provider adapter", principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg BeginLegacySend failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

func (s *PgStore) MarkSubmitted(ctx context.Context, attemptID, providerRequestID, responseRef, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(ctx, `
			UPDATE payment_initiation_attempts SET status = 'SUBMITTED', provider_request_id = $2, provider_response_ref = $3,
				submitted_at = NOW(), updated_at = NOW(), in_flight_since = NULL
			WHERE attempt_id = $1 AND status IN ('PREPARED', 'PENDING_UNKNOWN', 'SUBMITTING')
			RETURNING `+attemptColumns,
			attemptID, providerRequestID, responseRef,
		))
		if err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, a.TenantID, attemptID, domain.EventPaymentSubmitted, providerRequestID, principalID); err != nil {
			return err
		}
		return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.submitted", "PAYMENT_SUBMITTED",
			"payment-initiation-attempt", attemptID, attemptTenantString(a), a.LegalEntityID, principalID, correlationID,
			attemptEventData(a, map[string]any{"provider_ref": providerRequestID}))
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg MarkSubmitted failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

func (s *PgStore) MarkPendingUnknown(ctx context.Context, attemptID, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(ctx, `
			UPDATE payment_initiation_attempts SET status = 'PENDING_UNKNOWN', updated_at = NOW(), in_flight_since = NULL
			WHERE attempt_id = $1 AND status IN ('PREPARED', 'PENDING_UNKNOWN', 'SUBMITTING')
			RETURNING `+attemptColumns,
			attemptID,
		))
		if err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, a.TenantID, attemptID, domain.EventSubmissionAmbiguous, "", principalID); err != nil {
			return err
		}
		return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.ambiguous", "PAYMENT_SUBMISSION_AMBIGUOUS",
			"payment-initiation-attempt", attemptID, attemptTenantString(a), a.LegalEntityID, principalID, correlationID, attemptEventData(a, nil))
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg MarkPendingUnknown failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

func (s *PgStore) MarkRejected(ctx context.Context, attemptID, reason, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(ctx, `
			UPDATE payment_initiation_attempts SET status = 'REJECTED_BEFORE_SUBMISSION', rejection_reason = $2, updated_at = NOW(), in_flight_since = NULL
			WHERE attempt_id = $1 AND status IN ('PREPARED', 'PENDING_UNKNOWN', 'SUBMITTING')
			RETURNING `+attemptColumns,
			attemptID, reason,
		))
		if err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, a.TenantID, attemptID, domain.EventSubmissionRejected, reason, principalID); err != nil {
			return err
		}
		return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.rejected", "PAYMENT_SUBMISSION_REJECTED",
			"payment-initiation-attempt", attemptID, attemptTenantString(a), a.LegalEntityID, principalID, correlationID,
			attemptEventData(a, map[string]any{"reason": reason}))
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg MarkRejected failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

func (s *PgStore) CancelAttempt(ctx context.Context, attemptID, principalID string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(ctx, `
			UPDATE payment_initiation_attempts SET status = 'CANCELLED', updated_at = NOW()
			WHERE attempt_id = $1 AND status = 'PREPARED'
			RETURNING `+attemptColumns,
			attemptID,
		))
		if err != nil {
			return err
		}
		return s.recordEvent(ctx, tx, a.TenantID, attemptID, domain.EventAttemptCancelled, "", principalID)
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg CancelAttempt failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

func (s *PgStore) QuarantineAttempt(ctx context.Context, attemptID string, req domain.QuarantineRequest, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(ctx, `
			UPDATE payment_initiation_attempts SET status = 'QUARANTINED', quarantine_reason = $2, updated_at = NOW()
			WHERE attempt_id = $1 AND status IN ('PREPARED', 'PENDING_UNKNOWN')
			RETURNING `+attemptColumns,
			attemptID, req.Reason,
		))
		if err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, a.TenantID, attemptID, domain.EventAttemptQuarantined, req.Reason, principalID); err != nil {
			return err
		}
		return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.quarantined", domain.EventAttemptQuarantined,
			"payment-initiation-attempt", attemptID, attemptTenantString(a), a.LegalEntityID, principalID, correlationID,
			attemptEventData(a, map[string]any{"reason": req.Reason}))
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	if err != nil {
		s.log.Error("pg QuarantineAttempt failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

// ResolveAmbiguous is BNK-06's own honest admission that it cannot itself
// determine the true outcome of a PENDING_UNKNOWN attempt — only an
// operator, informed by BNK-07/reconciliation out-of-band, can. PY-03: in
// one transaction it records the outcome with its evidence and resolver
// (a SUBMITTED resolution sets the provider reference BNK-07 matches
// statements by), keeps the internal history, and enqueues the spec's own
// outcome event (PaymentSubmitted / PaymentSubmissionRejected), marked
// resolution MANUAL with the evidence reference, so downstream services
// learn the outcome. req must be normalized (domain.NormalizeResolution).
// Migration 000011 refuses, in the database too, a resolution without
// evidence or by the attempt's creator.
func (s *PgStore) ResolveAmbiguous(ctx context.Context, attemptID string, req domain.ResolveAmbiguousRequest, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	var a *domain.PaymentInitiationAttempt
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(ctx, `
			UPDATE payment_initiation_attempts SET status = $2, ambiguous_resolution_note = $3, resolved_at = NOW(), updated_at = NOW(),
				resolution_evidence_ref = $4, resolved_by_principal_id = $5,
				provider_request_id = CASE WHEN $2 = 'SUBMITTED' THEN $6 ELSE provider_request_id END,
				submitted_at = CASE WHEN $2 = 'SUBMITTED' THEN NOW() ELSE submitted_at END,
				rejection_reason = CASE WHEN $2 = 'REJECTED_BEFORE_SUBMISSION' THEN $3 ELSE rejection_reason END
			WHERE attempt_id = $1 AND status = 'PENDING_UNKNOWN'
			RETURNING `+attemptColumns,
			attemptID, string(req.ResolvedStatus), req.Note, req.EvidenceRef, principalID, req.ProviderRef,
		))
		if err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, a.TenantID, attemptID, domain.EventAmbiguousResolved, req.Note, principalID); err != nil {
			return err
		}
		resolution := map[string]any{"resolution": "MANUAL", "evidence_ref": req.EvidenceRef}
		if req.ResolvedStatus == domain.StatusSubmitted {
			resolution["provider_ref"] = req.ProviderRef
			return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.submitted", "PAYMENT_SUBMITTED",
				"payment-initiation-attempt", attemptID, attemptTenantString(a), a.LegalEntityID, principalID, correlationID,
				attemptEventData(a, resolution))
		}
		resolution["reason"] = req.Note
		return s.enqueueEvent(ctx, tx, "com.zoikosuite.banking.payment-initiation-attempt.rejected", "PAYMENT_SUBMISSION_REJECTED",
			"payment-initiation-attempt", attemptID, attemptTenantString(a), a.LegalEntityID, principalID, correlationID,
			attemptEventData(a, resolution))
	})
	if errors.Is(err, pgx.ErrNoRows) || isInvalidUUID(err) {
		return nil, domain.ErrInvalidTransition
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "payment_attempts_resolver_not_creator" {
		return nil, domain.ErrResolverIsCreator
	}
	if err != nil {
		s.log.Error("pg ResolveAmbiguous failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

func (s *PgStore) ListEvents(ctx context.Context, attemptID string) ([]domain.AttemptEvent, error) {
	var out []domain.AttemptEvent
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		// Explicit predicate, not RLS alone (same reasoning as FindAttempt).
		rows, err := tx.Query(ctx, `
			SELECT event_id, tenant_id, attempt_id, event_type, detail, actor_principal_id, created_at
			FROM attempt_events
			WHERE attempt_id = $1 AND (tenant_id IS NULL OR tenant_id::text = NULLIF($2, ''))
			ORDER BY created_at ASC`, attemptID, middleware.TenantFromContext(ctx))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.AttemptEvent
			if err := rows.Scan(&e.EventID, &e.TenantID, &e.AttemptID, &e.EventType, &nullString{&e.Detail}, &e.ActorPrincipalID, &e.CreatedAt); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if isInvalidUUID(err) {
		return nil, nil
	}
	if err != nil {
		s.log.Error("pg ListEvents failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}
