// Package store provides the PostgreSQL implementation of the obligations
// read and write model.
//
// This package is the ONLY layer that touches the database directly.
// No SQL appears in handlers or domain packages.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/events"
	"zoiko.io/obligations-svc/internal/middleware"
)

// mapPgError turns the Postgres failures that are really caller mistakes into
// domain errors, so they stop arriving at the handler as "the store is
// unavailable".
//
// obligation_id, legal_entity_id and jurisdiction_id are all uuid columns, so a
// mistyped one dies inside the driver as SQLSTATE 22P02 before any row is
// examined — and used to answer 503, an outage status for a typo in a URL.
func mapPgError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		return domain.ErrInvalidIdentifier
	}
	return err
}

// tenantOf reads the caller's tenant and refuses an unscoped call.
//
// Before migration 000003 this service had no tenant dimension at all, so every
// query below ran across every tenant's obligations. The predicate is explicit
// on each statement rather than left to row-level security, because these
// services connect as the database OWNER and Postgres exempts the owner from
// RLS unless the table is FORCEd — a policy alone would be a control that reads
// as present and does nothing at runtime.
func tenantOf(ctx context.Context) (string, error) {
	t := middleware.TenantFromContext(ctx)
	if t == "" {
		return "", domain.ErrTenantMissing
	}
	return t, nil
}

// withTenantTx runs fn inside a transaction with app.tenant_id installed, so
// the row-level security policy has something to compare against.
//
// set_config with a bound parameter, never a formatted string: the tenant id
// arrives on a request header, and board-resolutions-svc shipped
// `SET LOCAL app.tenant_id = '<header>'` — raw caller input interpolated into
// the one statement whose job is enforcing tenant isolation.
func (s *PgStore) withTenantTx(ctx context.Context, fn func(tx pgx.Tx, tenantID string) error) error {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, mapPgError(err))
	}
	if err := fn(tx, tenantID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	return nil
}

func (s *PgStore) withOutboxRelayTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.outbox_relay', 'true', true)"); err != nil {
		return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// insertOutboxEventTx persists the same canonical envelope the Kafka
// publisher emits, inside the caller's business transaction. This is the
// D10 guarantee: the obligation mutation and its event commit together.
func insertOutboxEventTx(ctx context.Context, tx pgx.Tx, tenantID, eventType, correlationID, legalEntityID, jurisdiction, actorID string, payload map[string]any) error {
	env := map[string]any{
		"event_id":        "evt-" + uuid.New().String(),
		"event_type":      eventType,
		"event_version":   "1.0",
		"emitted_at":      time.Now().UTC().Format(time.RFC3339),
		"schema_version":  "1.0",
		"source_service":  "obligations-svc",
		"tenant_id":       tenantID,
		"legal_entity_id": legalEntityID,
		"jurisdiction":    jurisdiction,
		"actor_id":        actorID,
		"correlation_id":  correlationID,
		"payload":         payload,
	}
	raw, err := json.Marshal(events.Canonical(env))
	if err != nil {
		return fmt.Errorf("event %q: marshal envelope: %w", eventType, err)
	}
	const query = `
		INSERT INTO event_outbox (tenant_id, event_type, event_payload, correlation_id)
		VALUES ($1, $2, $3, $4);`
	if _, err := tx.Exec(ctx, query, tenantID, eventType, raw, correlationID); err != nil {
		return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// CheckIdempotencyKey checks if an idempotency key has been processed before.
// Returns (alreadyProcessed bool, existingResourceID string, existingResourceType string, err error).
// If alreadyProcessed is true, the caller can return the existing resource.
// Verifies that the request hash matches to detect IDEMPOTENCY_MISMATCH.
func (s *PgStore) CheckIdempotencyKey(ctx context.Context, idempotencyKey, requestHash string) (bool, string, string, error) {
	const query = `
		SELECT resource_id, resource_type, request_hash
		FROM idempotency_keys
		WHERE tenant_id = $1 AND idempotency_key = $2;`

	var existingResourceID, existingResourceType, existingRequestHash string
	err := s.withTenantTx(ctx, func(tx pgx.Tx, txTenantID string) error {
		return tx.QueryRow(ctx, query, txTenantID, idempotencyKey).Scan(&existingResourceID, &existingResourceType, &existingRequestHash)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, "", "", nil
		}
		return false, "", "", fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}

	// Verify the request hash matches to detect IDEMPOTENCY_MISMATCH (API standard L381).
	if existingRequestHash != requestHash {
		return false, "", "", domain.ErrIdempotencyKeyConflict
	}

	return true, existingResourceID, existingResourceType, nil
}

// StoreIdempotencyKey records an idempotency key with its associated resource.
func (s *PgStore) StoreIdempotencyKey(ctx context.Context, idempotencyKey, requestHash, resourceID, resourceType string) error {
	const query = `
		INSERT INTO idempotency_keys (tenant_id, idempotency_key, request_hash, resource_id, resource_type)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (tenant_id, idempotency_key) DO NOTHING;`

	return s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		if _, err := tx.Exec(ctx, query, tenantID, idempotencyKey, requestHash, resourceID, resourceType); err != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		return nil
	})
}

// ComputeRequestHash computes a SHA256 hash of the request body for idempotency verification.
func ComputeRequestHash(body []byte) string {
	h := sha256.Sum256(body)
	return hex.EncodeToString(h[:])
}

// Store is the interface consumed by the handler for obligation/filing CRUD.
type Store interface {
	// CreateObligation inserts a new obligation idempotently.
	CreateObligation(ctx context.Context, params domain.CreateObligationParams) (*domain.Obligation, bool, error)

	// FindObligationByID returns the Obligation with the given obligation_id.
	FindObligationByID(ctx context.Context, obligationID string) (*domain.Obligation, error)

	// ListObligations returns obligations matching the given filter.
	ListObligations(ctx context.Context, filter domain.ListObligationsFilter) ([]*domain.Obligation, error)

	// UpdateObligationStatus transitions an obligation's status, enforcing
	// the legal state machine. Returns the updated obligation and whether
	// this call actually performed a transition (false = idempotent no-op,
	// the obligation was already in the requested status).
	// If expectedVersion > 0, the update will only succeed if the current
	// version matches (optimistic locking via If-Match).
	UpdateObligationStatus(ctx context.Context, obligationID, newStatus string, expectedVersion int, actorID, correlationID string) (*domain.Obligation, bool, error)

	// UpdateObligationWorkflow links or unlinks an obligation to/from a workflow instance.
	// Returns the updated obligation.
	UpdateObligationWorkflow(ctx context.Context, obligationID, workflowID, actorID, correlationID string) (*domain.Obligation, error)

	// CreateFilingRequirement inserts a new filing requirement under an
	// obligation. Fails with domain.ErrObligationNotFound if obligation_id
	// does not exist.
	CreateFilingRequirement(ctx context.Context, params domain.CreateFilingRequirementParams) (*domain.FilingRequirement, error)

	// ListFilingRequirements returns an obligation's filing requirements,
	// newest first, matching the filter. Fails with domain.ErrObligationNotFound if
	// obligation_id does not exist.
	ListFilingRequirements(ctx context.Context, filter domain.ListFilingRequirementsFilter) ([]*domain.FilingRequirement, error)

	// FindOverdueObligations returns obligations that are OPEN or IN_PROGRESS
	// and whose due_date has passed. Used by the overdue scheduler.
	// If tenantID is provided, only returns obligations for that tenant.
	// If empty, returns all obligations across all tenants (for scheduler).
	FindOverdueObligations(ctx context.Context, tenantID string) ([]*domain.Obligation, error)

	// GetTenantIDsWithObligations returns all tenant IDs that have at least one obligation.
	// Used by the overdue scheduler to iterate tenants.
	GetTenantIDsWithObligations(ctx context.Context) ([]string, error)

	// TransitionOverdue transitions an obligation to OVERDUE status.
	// Returns the updated obligation and whether a transition occurred.
	TransitionOverdue(ctx context.Context, obligationID string) (*domain.Obligation, bool, error)

	// Event outbox methods for reliable event publishing (D10 fix)
	AddEventToOutbox(ctx context.Context, eventType, correlationID, legalEntityID, jurisdiction, actorID, key string, payload map[string]any) error
	GetPendingOutboxEvents(ctx context.Context, limit int) ([]OutboxEvent, error)
	MarkOutboxEventPublished(ctx context.Context, outboxID string) error
	MarkOutboxEventFailed(ctx context.Context, outboxID string, errMsg string) error

	// ── Chunk 10: applicability decisions (doc7 §E2) ────────────────────────
	CreateApplicabilityDecision(ctx context.Context, params domain.CreateApplicabilityDecisionParams) (*domain.ApplicabilityDecision, bool, error)
	ListApplicabilityDecisions(ctx context.Context, obligationID, jurisdictionCode, entityRef string, limit int) ([]*domain.ApplicabilityDecision, error)
	FindCurrentApplicability(ctx context.Context, obligationID, jurisdictionCode, entityRef string) (*domain.CurrentApplicability, error)
}

// PgStore implements Store against a PostgreSQL cluster via pgxpool.
type PgStore struct {
	pool *pgxpool.Pool
	log  *zap.Logger
	// ledgerOn queues governance-ledger records with evaluate and waive
	// decisions (DL-5, SetDecisionLedger).
	ledgerOn bool
}

// New returns an open PgStore. Caller must call pool.Close() when done.
func New(pool *pgxpool.Pool, log *zap.Logger) *PgStore {
	return &PgStore{pool: pool, log: log}
}

// ── obligations ──────────────────────────────────────────────────────────────

// defaultListLimit bounds a register read whose caller did not choose a limit.
// It matches the HTTP handler's own default so the two cannot drift.
const defaultListLimit = 100

// obligationColumns is the standard SELECT column list shared by all
// obligation queries. Order must match scanObligation exactly.
const obligationColumns = `
	obligation_id,
	legal_entity_id,
	jurisdiction_id,
	workflow_id,
	obligation_source_type,
	obligation_source_id,
	obligation_code,
	obligation_type,
	obligation_status,
	due_date,
	severity_level,
	responsible_function,
	source_reference,
	created_at,
	created_by_principal_id,
	updated_at,
	closed_at,
	version,
	obligation_definition_id,
	definition_version,
	lifecycle_model,
	clock_class,
	extracted_by_ai,
	validated_at,
	validated_by,
	source_clause_id,
	trigger_description,
	calculation_method,
	scheduled_at,
	scheduled_by,
	due_soon_marked_at,
	due_marked_at,
	due_marked_by,
	in_progress_at,
	in_progress_by,
	fulfilled_at,
	fulfilled_by,
	fulfillment_evidence_ref,
	waived_at,
	waived_by,
	waiver_authority_reference,
	waiver_reason_code,
	not_applicable_at,
	not_applicable_by,
	not_applicable_reason,
	breached_at,
	breached_by,
	breach_note,
	disputed_at,
	disputed_by,
	dispute_reason,
	superseded_by_obligation_id,
	effective_from,
	effective_to,
	title,
	description,
	owner_principal_id`

// scanObligation scans one row produced by an obligationColumns SELECT.
func scanObligation(row pgx.Row) (*domain.Obligation, error) {
	o := &domain.Obligation{}
	err := row.Scan(
		&o.ObligationID,
		&o.LegalEntityID,
		&o.JurisdictionID,
		&o.WorkflowID,
		&o.ObligationSourceType,
		&o.ObligationSourceID,
		&o.ObligationCode,
		&o.ObligationType,
		&o.ObligationStatus,
		&o.DueDate,
		&o.SeverityLevel,
		&o.ResponsibleFunction,
		&o.SourceReference,
		&o.CreatedAt,
		&o.CreatedByPrincipalID,
		&o.UpdatedAt,
		&o.ClosedAt,
		&o.Version,
		&o.ObligationDefinitionID,
		&o.DefinitionVersion,
		&o.LifecycleModel,
		&o.ClockClass,
		&o.ExtractedByAI,
		&o.ValidatedAt,
		&o.ValidatedBy,
		&o.SourceClauseID,
		&o.TriggerDescription,
		&o.CalculationMethod,
		&o.ScheduledAt,
		&o.ScheduledBy,
		&o.DueSoonMarkedAt,
		&o.DueMarkedAt,
		&o.DueMarkedBy,
		&o.InProgressAt,
		&o.InProgressBy,
		&o.FulfilledAt,
		&o.FulfilledBy,
		&o.FulfillmentEvidenceRef,
		&o.WaivedAt,
		&o.WaivedBy,
		&o.WaiverAuthorityReference,
		&o.WaiverReasonCode,
		&o.NotApplicableAt,
		&o.NotApplicableBy,
		&o.NotApplicableReason,
		&o.BreachedAt,
		&o.BreachedBy,
		&o.BreachNote,
		&o.DisputedAt,
		&o.DisputedBy,
		&o.DisputeReason,
		&o.SupersededByObligationID,
		&o.EffectiveFrom,
		&o.EffectiveTo,
		&o.Title,
		&o.Description,
		&o.OwnerPrincipalID,
	)
	return o, err
}

// FindObligationByID looks up an obligation by its UUID primary key.
func (s *PgStore) FindObligationByID(ctx context.Context, obligationID string) (*domain.Obligation, error) {
	// Another tenant's obligation reads as not-found — the same answer as one
	// that does not exist, deliberately, so a caller cannot probe for the
	// existence of records they may not read.
	const query = `
		SELECT ` + obligationColumns + `
		FROM obligations
		WHERE obligation_id = $1 AND tenant_id = $2;`

	var o *domain.Obligation
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		var scanErr error
		o, scanErr = scanObligation(tx.QueryRow(ctx, query, obligationID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrObligationNotFound
		}
		if errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
			// An id that cannot be a UUID names no obligation, which is
			// exactly what "not found" means.
			return nil, domain.ErrObligationNotFound
		}
		s.log.Error("pg FindObligationByID failed", zap.String("obligation_id", obligationID), zap.Error(err))
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	return o, nil
}

// CreateObligation inserts a new obligation or returns the existing one on
// dedup match by obligation_code.
func (s *PgStore) CreateObligation(ctx context.Context, params domain.CreateObligationParams) (*domain.Obligation, bool, error) {
	if params.ObligationID == "" {
		params.ObligationID = uuid.New().String()
	}

	// ON CONFLICT (tenant_id, obligation_code), not (obligation_code).
	//
	// The dedup key used to be global, and creation is idempotent on it —
	// conflict, then look up and return the existing row. So a second tenant
	// registering an ordinary code like "VAT-Q1-2026" did not create their
	// obligation: they received the FIRST tenant's, complete with that
	// tenant's legal entity, due date and source reference, as a 200. One
	// tenant's compliance register answering with another's record, straight
	// down the documented happy path.
	// lifecycle_model/clock_class default via COALESCE against the column's
	// own DEFAULT when the caller leaves them empty, so every existing
	// caller (which never sets these two params) gets exactly the same row
	// it got before this field existed — LEGACY / REGULATORY, as before.
	// obligation_status's initial value depends on the lifecycle: LEGACY
	// keeps the pre-existing literal 'OPEN'; EXTENDED starts at CANDIDATE
	// when AI-extracted (LEG-07 §9.1: AI extraction cannot activate without
	// validation) or PLANNED otherwise.
	const query = `
		INSERT INTO obligations (
			obligation_id, tenant_id, legal_entity_id, jurisdiction_id, workflow_id, obligation_source_type,
			obligation_source_id, obligation_code, obligation_type, due_date,
			severity_level, responsible_function, source_reference, created_by_principal_id,
			obligation_definition_id, definition_version,
			lifecycle_model, clock_class, extracted_by_ai, source_clause_id,
			trigger_description, calculation_method, effective_from, effective_to,
			obligation_status, title, description, owner_principal_id
		)
		VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
			COALESCE(NULLIF($17, ''), 'LEGACY'),
			COALESCE(NULLIF($18, ''), 'REGULATORY'),
			$19, NULLIF($20, ''), NULLIF($21, ''), NULLIF($22, ''), $23, $24,
			CASE
				WHEN COALESCE(NULLIF($17, ''), 'LEGACY') <> 'EXTENDED' THEN 'OPEN'
				WHEN $19 THEN 'CANDIDATE'
				ELSE 'PLANNED'
			END,
			NULLIF(btrim($25), ''), NULLIF(btrim($26), ''), NULLIF(btrim($27), '')
		)
		ON CONFLICT (tenant_id, obligation_code)
		DO NOTHING
		RETURNING ` + obligationColumns + `;`

	// Conflict on (tenant_id, obligation_code). Look the existing one up
	// within THIS tenant — a lookup by code alone is what made the replay
	// cross-tenant in the first place.
	const lookupQuery = `
		SELECT ` + obligationColumns + `
		FROM obligations
		WHERE obligation_code = $1 AND tenant_id = $2;`

	// The insert and the on-conflict lookup share one transaction, which is
	// also what installs app.tenant_id. Both matter: the two statements are one
	// idempotency decision and should not straddle a commit, and every
	// statement this store makes has to carry the tenant scope or the
	// row-level security policy filters it to nothing once the service stops
	// connecting as a superuser.
	var (
		o       *domain.Obligation
		created bool
	)
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		var definitionID *string
		var definitionVersion *int
		if params.ObligationDefinitionID != "" {
			// Raised from a definition: pin its current version, and refuse an
			// entity the definition does not bind. Read under the same
			// transaction as the insert so a concurrent supersede cannot pin
			// a version the content was not taken from.
			v, err := s.pinDefinitionTx(ctx, tx, tenantID, params.ObligationDefinitionID, params.LegalEntityID, params.DueDate)
			if err != nil {
				return err
			}
			if params.DefinitionVersion != 0 && params.DefinitionVersion != v {
				return domain.ErrVersionMismatch
			}
			definitionID, definitionVersion = &params.ObligationDefinitionID, &v
		}

		var scanErr error
		o, scanErr = scanObligation(tx.QueryRow(ctx, query,
			params.ObligationID, tenantID, params.LegalEntityID, params.JurisdictionID, params.WorkflowID, params.ObligationSourceType,
			params.ObligationSourceID, params.ObligationCode, params.ObligationType, params.DueDate,
			params.SeverityLevel, params.ResponsibleFunction, params.SourceReference, params.CreatedByPrincipalID,
			definitionID, definitionVersion,
			params.LifecycleModel, params.ClockClass, params.ExtractedByAI, params.SourceClauseID,
			params.TriggerDescription, params.CalculationMethod, params.EffectiveFrom, params.EffectiveTo,
			params.Title, params.Description, params.OwnerPrincipalID,
		))
		if scanErr == nil {
			created = true
			return insertOutboxEventTx(ctx, tx, tenantID, "obligation.created", params.CorrelationID,
				o.LegalEntityID, o.JurisdictionID, o.CreatedByPrincipalID, map[string]any{
					"obligation_id":            o.ObligationID,
					"legal_entity_id":          o.LegalEntityID,
					"jurisdiction_id":          o.JurisdictionID,
					"obligation_code":          o.ObligationCode,
					"obligation_type":          o.ObligationType,
					"due_date":                 o.DueDate,
					"severity_level":           o.SeverityLevel,
					"source_reference":         o.SourceReference,
					"created_by_principal_id":  o.CreatedByPrincipalID,
					"created_at":               o.CreatedAt,
					"obligation_definition_id": o.ObligationDefinitionID,
					"definition_version":       o.DefinitionVersion,
					"title":                    o.Title,
					"owner_principal_id":       o.OwnerPrincipalID,
				})
		}
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			if errors.Is(mapPgError(scanErr), domain.ErrInvalidIdentifier) {
				return domain.ErrInvalidIdentifier
			}
			// A caller-supplied obligation_id that is already taken is not
			// covered by ON CONFLICT (tenant_id, obligation_code); it used to
			// surface as 503. It is the caller's conflict.
			var pgErr *pgconn.PgError
			if errors.As(scanErr, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "obligations_pkey" {
				return domain.ErrObligationIDConflict
			}
			s.log.Error("pg CreateObligation failed", zap.Error(scanErr))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
		}

		o, scanErr = scanObligation(tx.QueryRow(ctx, lookupQuery, params.ObligationCode, tenantID))
		if scanErr != nil {
			s.log.Error("pg CreateObligation lookup existing failed", zap.Error(scanErr))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if created {
		return o, true, nil
	}

	if o.LegalEntityID != params.LegalEntityID ||
		o.JurisdictionID != params.JurisdictionID ||
		o.ObligationType != params.ObligationType ||
		// The source and the lifecycle are part of what the obligation is:
		// a repeat naming others used to answer 200 with the stored row,
		// silently dropping them (live test 21 Dec 2026). The optional ones
		// match when left out, like title and owner below.
		o.ObligationSourceType != params.ObligationSourceType ||
		o.ObligationSourceID != params.ObligationSourceID ||
		(strings.TrimSpace(params.LifecycleModel) != "" && o.LifecycleModel != params.LifecycleModel) ||
		(strings.TrimSpace(params.ClockClass) != "" && o.ClockClass != params.ClockClass) ||
		(params.ExtractedByAI && !o.ExtractedByAI) ||
		differsWhenSet(o.SourceClauseID, params.SourceClauseID) ||
		differsWhenSet(o.TriggerDescription, params.TriggerDescription) ||
		differsWhenSet(o.CalculationMethod, params.CalculationMethod) ||
		!o.DueDate.Equal(params.DueDate) ||
		o.SeverityLevel != params.SeverityLevel ||
		o.SourceReference != params.SourceReference ||
		o.ResponsibleFunction != params.ResponsibleFunction ||
		(o.ObligationDefinitionID == nil) != (params.ObligationDefinitionID == "") ||
		(o.ObligationDefinitionID != nil && *o.ObligationDefinitionID != params.ObligationDefinitionID) ||
		// A repeat that names a title or owner must name the stored one: a
		// replay never silently discards an attribute it was asked to record.
		// A repeat that omits them (callers written before 000018) still
		// matches.
		differsWhenSet(o.Title, params.Title) ||
		differsWhenSet(o.Description, params.Description) ||
		differsWhenSet(o.OwnerPrincipalID, params.OwnerPrincipalID) {
		s.log.Warn("obligation dedup match but attribute mismatch (409 conflict)",
			zap.String("existing_id", o.ObligationID),
			zap.String("req_id", params.ObligationID),
		)
		return nil, false, domain.ErrConflict
	}

	return o, false, nil
}

// differsWhenSet reports whether a requested optional attribute (non-blank)
// differs from the stored one.
func differsWhenSet(stored *string, requested string) bool {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return false
	}
	return stored == nil || *stored != requested
}

// ListObligations returns obligations matching the given filter, newest
// (by created_at) first. Filters are applied only where set on the filter.
func (s *PgStore) ListObligations(ctx context.Context, filter domain.ListObligationsFilter) ([]*domain.Obligation, error) {
	tenantID, err := tenantOf(ctx)
	if err != nil {
		return nil, err
	}
	// A filter may narrow a read, never widen it to another tenant.
	if filter.TenantID != "" && filter.TenantID != tenantID {
		return nil, domain.ErrTenantMissing
	}

	query := `SELECT ` + obligationColumns + ` FROM obligations WHERE tenant_id = $1`
	args := []any{tenantID}

	addFilter := func(clause string, value any) {
		args = append(args, value)
		query += fmt.Sprintf(" AND %s $%d", clause, len(args))
	}

	if filter.LegalEntityID != "" {
		addFilter("legal_entity_id =", filter.LegalEntityID)
	}
	if filter.JurisdictionID != "" {
		addFilter("jurisdiction_id =", filter.JurisdictionID)
	}
	if filter.ObligationType != "" {
		addFilter("obligation_type =", filter.ObligationType)
	}
	if filter.Status != "" {
		addFilter("obligation_status =", filter.Status)
	}
	if filter.DueBefore != nil {
		addFilter("due_date <=", *filter.DueBefore)
	}
	if filter.DueAfter != nil {
		addFilter("due_date >=", *filter.DueAfter)
	}
	if filter.OwnerPrincipalID != "" {
		addFilter("owner_principal_id =", filter.OwnerPrincipalID)
	}
	// Keyset continuation: rows strictly after the previous page's last row in
	// (created_at DESC, obligation_id DESC) order. Unlike OFFSET it neither
	// skips nor repeats a row when obligations are added between pages.
	if filter.AfterCreatedAt != nil && filter.AfterID != "" {
		args = append(args, *filter.AfterCreatedAt, filter.AfterID)
		query += fmt.Sprintf(" AND (created_at, obligation_id) < ($%d, $%d::uuid)", len(args)-1, len(args))
	}
	// created_at alone is not a total order — two obligations recorded in the
	// same transaction share a timestamp and Postgres may return them in
	// either order, so a paged read could show one row twice and skip another.
	// The primary key breaks the tie.
	query += " ORDER BY created_at DESC, obligation_id DESC"
	// A non-positive limit means "the caller did not choose one", not "return
	// nothing". The HTTP handler defaults this to 100 and rejects anything
	// outside 1..500, but the store must not depend on that: a zero-value
	// filter from any other caller became LIMIT 0, and an empty answer on a
	// statutory compliance register reads as "this tenant owes nothing".
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	args = append(args, limit)
	query += fmt.Sprintf(" LIMIT $%d", len(args))
	args = append(args, filter.Offset)
	query += fmt.Sprintf(" OFFSET $%d;", len(args))

	// Executed inside the tenant-scoped transaction. The explicit
	// `tenant_id = $1` predicate above is what isolates tenants today; this is
	// what lets the row-level security policy do it as well, instead of the
	// policy being filtered out of existence the moment the service connects as
	// something other than a superuser.
	var results []*domain.Obligation
	err = s.withTenantTx(ctx, func(tx pgx.Tx, _ string) error {
		rows, qErr := tx.Query(ctx, query, args...)
		if qErr != nil {
			if errors.Is(mapPgError(qErr), domain.ErrInvalidIdentifier) {
				return domain.ErrInvalidIdentifier
			}
			s.log.Error("pg ListObligations failed", zap.Error(qErr))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, qErr)
		}
		defer rows.Close()

		for rows.Next() {
			o, scanErr := scanObligation(rows)
			if scanErr != nil {
				s.log.Error("pg ListObligations scan failed", zap.Error(scanErr))
				return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
			}
			results = append(results, o)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			s.log.Error("pg ListObligations rows error", zap.Error(rowsErr))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, rowsErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// legalTransitions is the obligation_status state machine (domain.ObligationTransitions).
var legalTransitions = domain.ObligationTransitions

// UpdateObligationStatus transitions an obligation's status. Idempotent:
// requesting the status the obligation is already in returns the unchanged
// record with transitioned=false, not an error — mirrors
// policy-svc's ActivateVersion idempotency contract.
// If expectedVersion > 0, the update will only succeed if the current
// version matches (optimistic locking via If-Match).
func (s *PgStore) UpdateObligationStatus(ctx context.Context, obligationID, newStatus string, expectedVersion int, actorID, correlationID string) (*domain.Obligation, bool, error) {
	var updated *domain.Obligation
	transitioned := false

	// The status check and the write share ONE transaction and ONE row lock.
	//
	// They used to be two statements with no lock between them: read the
	// current status, decide the transition was legal, then UPDATE. Two
	// concurrent requests both read OPEN, both decided CLOSED was legal, and
	// both wrote — so an obligation could be closed twice, with the second
	// close overwriting closed_at and the state machine never noticing. On a
	// statutory compliance register, "when was this closed" is the whole point
	// of the record.
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		const lockQuery = `
			SELECT ` + obligationColumns + `
			FROM obligations
			WHERE obligation_id = $1 AND tenant_id = $2
			FOR UPDATE;`

		current, err := scanObligation(tx.QueryRow(ctx, lockQuery, obligationID, tenantID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrObligationNotFound
			}
			if mapped := mapPgError(err); errors.Is(mapped, domain.ErrInvalidIdentifier) {
				return domain.ErrObligationNotFound
			}
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}

		// Optimistic locking: if expectedVersion > 0, verify it matches.
		if expectedVersion > 0 && current.Version != expectedVersion {
			return domain.ErrVersionMismatch
		}

		// Requesting the status it already holds is a no-op, not an error —
		// the same idempotency contract as policy-svc's ActivateVersion.
		if current.ObligationStatus == newStatus {
			updated = current
			return nil
		}

		legal := false
		for _, candidate := range legalTransitions[current.ObligationStatus] {
			if candidate == newStatus {
				legal = true
				break
			}
		}
		if !legal {
			return domain.ErrInvalidTransition
		}

		const updateQuery = `
			UPDATE obligations
			SET obligation_status = $1,
			    updated_at = NOW(),
			    closed_at = CASE WHEN $1::VARCHAR = 'CLOSED' THEN NOW() ELSE closed_at END,
			    version = version + 1
			WHERE obligation_id = $2 AND tenant_id = $3
			RETURNING ` + obligationColumns + `;`

		updated, err = scanObligation(tx.QueryRow(ctx, updateQuery, newStatus, obligationID, tenantID))
		if err != nil {
			s.log.Error("pg UpdateObligationStatus failed",
				zap.String("obligation_id", obligationID),
				zap.String("new_status", newStatus),
				zap.Error(err),
			)
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		transitioned = true
		updatedEvent := map[string]any{
			"obligation_id":     updated.ObligationID,
			"obligation_status": updated.ObligationStatus,
			"previous_status":   current.ObligationStatus,
			"changed_fields":    []string{"obligation_status"},
			"version":           updated.Version,
			"updated_at":        updated.UpdatedAt,
		}
		if err := insertOutboxEventTx(ctx, tx, tenantID, "obligation.updated", correlationID,
			updated.LegalEntityID, updated.JurisdictionID, actorID, updatedEvent); err != nil {
			return err
		}
		switch updated.ObligationStatus {
		case "OVERDUE":
			if err := insertOutboxEventTx(ctx, tx, tenantID, "obligation.overdue", correlationID,
				updated.LegalEntityID, updated.JurisdictionID, actorID, map[string]any{
					"obligation_id": updated.ObligationID,
					"due_date":      updated.DueDate,
				}); err != nil {
				return err
			}
		case "CLOSED":
			if err := insertOutboxEventTx(ctx, tx, tenantID, "obligation.closed", correlationID,
				updated.LegalEntityID, updated.JurisdictionID, actorID, map[string]any{
					"obligation_id": updated.ObligationID,
					"closed_at":     updated.ClosedAt,
				}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return updated, transitioned, nil
}

// extendedTransitions enumerates the WFC-05 (spec §7.2) obligation_status
// state machine, used only when the obligation's lifecycle_model is
// EXTENDED. Entirely separate from legalTransitions/UpdateObligationStatus
// above, which remains the LEGACY machine, unchanged.
//
// FULFILLED, WAIVED, NOT_APPLICABLE and SUPERSEDED are terminal — none is a
// key here, mirroring legalTransitions' treatment of CLOSED. BREACHED and
// DISPUTED (carried over from obligation-tracking-svc, not named in spec
// §7.2) are not terminal: a breach can still be disputed, and a dispute
// resolved back into the live clock.
var extendedTransitions = domain.ExtendedTransitions

// ValidateExtractedObligation moves a CANDIDATE obligation (one created with
// ExtractedByAI=true) to PLANNED, recording who validated it. LEG-07 §9.1:
// "AI extraction cannot activate obligation without validation" — this is
// the only path out of CANDIDATE for an AI-extracted obligation.
func (s *PgStore) ValidateExtractedObligation(ctx context.Context, obligationID, validatedBy, correlationID string) (*domain.Obligation, error) {
	var updated *domain.Obligation
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		const lockQuery = `SELECT ` + obligationColumns + ` FROM obligations WHERE obligation_id = $1 AND tenant_id = $2 FOR UPDATE;`
		current, err := scanObligation(tx.QueryRow(ctx, lockQuery, obligationID, tenantID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
				return domain.ErrObligationNotFound
			}
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		if current.LifecycleModel != domain.LifecycleModelExtended {
			return domain.ErrWrongLifecycleModel
		}
		if current.ObligationStatus != domain.ExtendedStatusCandidate {
			return domain.ErrNotCandidate
		}

		const updateQuery = `
			UPDATE obligations
			SET obligation_status = '` + domain.ExtendedStatusPlanned + `',
			    validated_at = NOW(),
			    validated_by = $1,
			    updated_at = NOW(),
			    version = version + 1
			WHERE obligation_id = $2 AND tenant_id = $3
			RETURNING ` + obligationColumns + `;`
		updated, err = scanObligation(tx.QueryRow(ctx, updateQuery, validatedBy, obligationID, tenantID))
		if err != nil {
			s.log.Error("pg ValidateExtractedObligation failed", zap.String("obligation_id", obligationID), zap.Error(err))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		return insertOutboxEventTx(ctx, tx, tenantID, "obligation.validated", correlationID,
			updated.LegalEntityID, updated.JurisdictionID, validatedBy, map[string]any{
				"obligation_id": updated.ObligationID,
				"validated_by":  validatedBy,
				"validated_at":  updated.ValidatedAt,
			})
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// extendedTerminalEvents names the outbox event emitted for each terminal
// (or otherwise notable) EXTENDED status, beyond the always-written
// "obligation.updated". Deliberately a separate, finer-grained vocabulary
// from the LEGACY machine's obligation.overdue/obligation.closed — nothing
// consumes these yet (this is a new lifecycle, not a reinterpretation of an
// existing one), so adding them is purely additive.
var extendedTerminalEvents = map[string]string{
	domain.ExtendedStatusDueSoon:       "obligation.due_soon",
	domain.ExtendedStatusOverdue:       "obligation.overdue",
	domain.ExtendedStatusFulfilled:     "obligation.fulfilled",
	domain.ExtendedStatusWaived:        "obligation.waived",
	domain.ExtendedStatusNotApplicable: "obligation.not_applicable",
	domain.ExtendedStatusSuperseded:    "obligation.superseded",
	domain.ExtendedStatusBreached:      "obligation.breached",
	domain.ExtendedStatusDisputed:      "obligation.disputed",
}

// TransitionExtended moves an EXTENDED obligation through the WFC-05 state
// machine. Idempotent (requesting the current status is a no-op), optimistic
// locking via expectedVersion (0 skips the check), and fails closed on an
// illegal transition or missing required evidence for the target status —
// see domain.ExtendedTransitionEvidence's doc comment for which fields each
// target status requires.
func (s *PgStore) TransitionExtended(ctx context.Context, obligationID, newStatus string, expectedVersion int, actorID, correlationID string, evidence domain.ExtendedTransitionEvidence) (*domain.Obligation, bool, error) {
	var updated *domain.Obligation
	transitioned := false

	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		const lockQuery = `SELECT ` + obligationColumns + ` FROM obligations WHERE obligation_id = $1 AND tenant_id = $2 FOR UPDATE;`
		current, err := scanObligation(tx.QueryRow(ctx, lockQuery, obligationID, tenantID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
				return domain.ErrObligationNotFound
			}
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		if current.LifecycleModel != domain.LifecycleModelExtended {
			return domain.ErrWrongLifecycleModel
		}
		if expectedVersion > 0 && current.Version != expectedVersion {
			return domain.ErrVersionMismatch
		}
		if current.ObligationStatus == newStatus {
			updated = current
			return nil
		}

		legal := false
		for _, candidate := range extendedTransitions[current.ObligationStatus] {
			if candidate == newStatus {
				legal = true
				break
			}
		}
		if !legal {
			return domain.ErrInvalidTransition
		}

		// Per-target-status evidence requirements (spec §7.1/§9).
		switch newStatus {
		case domain.ExtendedStatusActive:
			if evidence.TriggerDescription == "" || evidence.CalculationMethod == "" {
				return domain.ErrAmbiguousDueDateBasis
			}
		case domain.ExtendedStatusFulfilled:
			// R-INV-14: no fulfilment without evidence.
			if strings.TrimSpace(evidence.FulfillmentEvidenceRef) == "" {
				return domain.ErrFulfilmentEvidenceRequired
			}
		case domain.ExtendedStatusWaived:
			if evidence.WaiverAuthorityReference == "" || evidence.WaiverReasonCode == "" {
				return domain.ErrWaiverEvidenceRequired
			}
		case domain.ExtendedStatusNotApplicable:
			if evidence.NotApplicableReason == "" {
				return domain.ErrNotApplicableEvidenceRequired
			}
		// The three below were accepted bare until 21 Dec 2026 (live test):
		// a supersession with no successor link (spec §7.1), a breach with no
		// note and a dispute with no reason.
		case domain.ExtendedStatusSuperseded:
			successor := strings.TrimSpace(evidence.SupersededByObligationID)
			if successor == "" {
				return domain.ErrSuccessorRequired
			}
			if _, err := uuid.Parse(successor); err != nil {
				return fmt.Errorf("%w: superseded_by_obligation_id is not a UUID", domain.ErrInvalidField)
			}
			if successor == obligationID {
				return fmt.Errorf("%w: an obligation cannot supersede itself", domain.ErrInvalidField)
			}
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM obligations WHERE obligation_id = $1 AND tenant_id = $2)`,
				successor, tenantID).Scan(&exists); err != nil {
				return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
			}
			if !exists {
				return domain.ErrSuccessorNotFound
			}
			evidence.SupersededByObligationID = successor
		case domain.ExtendedStatusBreached:
			if strings.TrimSpace(evidence.BreachNote) == "" {
				return domain.ErrBreachNoteRequired
			}
		case domain.ExtendedStatusDisputed:
			if strings.TrimSpace(evidence.DisputeReason) == "" {
				return domain.ErrDisputeReasonRequired
			}
		}

		const updateQuery = `
			UPDATE obligations
			SET obligation_status = $1,
			    updated_at = NOW(),
			    version = version + 1,
			    trigger_description   = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusActive + `' THEN $4 ELSE trigger_description END,
			    calculation_method    = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusActive + `' THEN $5 ELSE calculation_method END,
			    scheduled_at          = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusActive + `' THEN NOW() ELSE scheduled_at END,
			    scheduled_by          = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusActive + `' THEN $3 ELSE scheduled_by END,
			    due_soon_marked_at    = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusDueSoon + `' THEN NOW() ELSE due_soon_marked_at END,
			    due_marked_at         = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusDue + `' THEN NOW() ELSE due_marked_at END,
			    due_marked_by         = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusDue + `' THEN $3 ELSE due_marked_by END,
			    in_progress_at        = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusInProgress + `' THEN NOW() ELSE in_progress_at END,
			    in_progress_by        = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusInProgress + `' THEN $3 ELSE in_progress_by END,
			    fulfilled_at          = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusFulfilled + `' THEN NOW() ELSE fulfilled_at END,
			    fulfilled_by          = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusFulfilled + `' THEN $3 ELSE fulfilled_by END,
			    fulfillment_evidence_ref = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusFulfilled + `' THEN NULLIF($6, '') ELSE fulfillment_evidence_ref END,
			    waived_at                  = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusWaived + `' THEN NOW() ELSE waived_at END,
			    waived_by                  = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusWaived + `' THEN $3 ELSE waived_by END,
			    waiver_authority_reference = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusWaived + `' THEN NULLIF($7, '') ELSE waiver_authority_reference END,
			    waiver_reason_code         = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusWaived + `' THEN NULLIF($8, '') ELSE waiver_reason_code END,
			    not_applicable_at     = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusNotApplicable + `' THEN NOW() ELSE not_applicable_at END,
			    not_applicable_by     = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusNotApplicable + `' THEN $3 ELSE not_applicable_by END,
			    not_applicable_reason = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusNotApplicable + `' THEN NULLIF($9, '') ELSE not_applicable_reason END,
			    breached_at  = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusBreached + `' THEN NOW() ELSE breached_at END,
			    breached_by  = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusBreached + `' THEN $3 ELSE breached_by END,
			    breach_note  = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusBreached + `' THEN NULLIF($10, '') ELSE breach_note END,
			    disputed_at    = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusDisputed + `' THEN NOW() ELSE disputed_at END,
			    disputed_by    = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusDisputed + `' THEN $3 ELSE disputed_by END,
			    dispute_reason = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusDisputed + `' THEN NULLIF($11, '') ELSE dispute_reason END,
			    superseded_by_obligation_id = CASE WHEN $1::VARCHAR = '` + domain.ExtendedStatusSuperseded + `' THEN NULLIF($12, '')::uuid ELSE superseded_by_obligation_id END
			WHERE obligation_id = $2 AND tenant_id = $13
			RETURNING ` + obligationColumns + `;`

		updated, err = scanObligation(tx.QueryRow(ctx, updateQuery,
			newStatus, obligationID, actorID,
			evidence.TriggerDescription, evidence.CalculationMethod,
			evidence.FulfillmentEvidenceRef,
			evidence.WaiverAuthorityReference, evidence.WaiverReasonCode,
			evidence.NotApplicableReason,
			evidence.BreachNote,
			evidence.DisputeReason,
			evidence.SupersededByObligationID,
			tenantID,
		))
		if err != nil {
			s.log.Error("pg TransitionExtended failed",
				zap.String("obligation_id", obligationID), zap.String("new_status", newStatus), zap.Error(err))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		transitioned = true

		if err := insertOutboxEventTx(ctx, tx, tenantID, "obligation.updated", correlationID,
			updated.LegalEntityID, updated.JurisdictionID, actorID, map[string]any{
				"obligation_id":     updated.ObligationID,
				"obligation_status": updated.ObligationStatus,
				"previous_status":   current.ObligationStatus,
				"version":           updated.Version,
				"updated_at":        updated.UpdatedAt,
			}); err != nil {
			return err
		}
		if eventType, ok := extendedTerminalEvents[newStatus]; ok {
			if err := insertOutboxEventTx(ctx, tx, tenantID, eventType, correlationID,
				updated.LegalEntityID, updated.JurisdictionID, actorID, map[string]any{
					"obligation_id": updated.ObligationID,
				}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return updated, transitioned, nil
}

// UpdateObligationWorkflow links or unlinks an obligation to/from a workflow instance.
// An empty workflowID unlinks the obligation. The obligation.updated event is
// written to the outbox in the same transaction as the link change.
func (s *PgStore) UpdateObligationWorkflow(ctx context.Context, obligationID, workflowID, actorID, correlationID string) (*domain.Obligation, error) {
	var updated *domain.Obligation

	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		const query = `
			UPDATE obligations
			SET workflow_id = $1,
			    updated_at = NOW(),
			    version = version + 1
			WHERE obligation_id = $2 AND tenant_id = $3
			RETURNING ` + obligationColumns + `;`

		var wfID *string
		if workflowID != "" {
			wfID = &workflowID
		}

		var err error
		updated, err = scanObligation(tx.QueryRow(ctx, query, wfID, obligationID, tenantID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrObligationNotFound
			}
			if mapped := mapPgError(err); errors.Is(mapped, domain.ErrInvalidIdentifier) {
				return domain.ErrObligationNotFound
			}
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		return insertOutboxEventTx(ctx, tx, tenantID, "obligation.updated", correlationID,
			updated.LegalEntityID, updated.JurisdictionID, actorID, map[string]any{
				"obligation_id":     updated.ObligationID,
				"obligation_status": updated.ObligationStatus,
				"workflow_id":       updated.WorkflowID,
				"changed_fields":    []string{"workflow_id"},
				"version":           updated.Version,
				"updated_at":        updated.UpdatedAt,
			})
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// ── filing_requirements ──────────────────────────────────────────────────────

const filingRequirementColumns = `
	filing_requirement_id,
	obligation_id,
	filing_type,
	filing_authority,
	submission_channel,
	filing_status,
	created_at,
	updated_at,
	row_version,
	jurisdiction_id,
	period_key,
	due_date,
	submission_reference,
	submitted_at,
	submitted_by,
	confirmation_reference,
	confirmed_at,
	rejection_reason,
	notes`

func scanFilingRequirement(row pgx.Row) (*domain.FilingRequirement, error) {
	f := &domain.FilingRequirement{}
	err := row.Scan(
		&f.FilingRequirementID,
		&f.ObligationID,
		&f.FilingType,
		&f.FilingAuthority,
		&f.SubmissionChannel,
		&f.FilingStatus,
		&f.CreatedAt,
		&f.UpdatedAt,
		&f.RowVersion,
		&f.JurisdictionID,
		&f.PeriodKey,
		&f.DueDate,
		&f.SubmissionReference,
		&f.SubmittedAt,
		&f.SubmittedBy,
		&f.ConfirmationReference,
		&f.ConfirmedAt,
		&f.RejectionReason,
		&f.Notes,
	)
	return f, err
}

// CreateFilingRequirement inserts a new filing requirement under an
// obligation. Validates the parent obligation exists first — mirrors
// policy-svc's CreatePolicyVersion validating its parent policy exists,
// rather than relying on a bare FK-violation error to surface as a
// misleading 503.
//
// Idempotent on (tenant_id, obligation_id, filing_type, filing_authority, submission_channel).
// A repeat request with identical attributes returns the existing record.
func (s *PgStore) CreateFilingRequirement(ctx context.Context, params domain.CreateFilingRequirementParams) (*domain.FilingRequirement, error) {
	if _, err := s.FindObligationByID(ctx, params.ObligationID); err != nil {
		return nil, err
	}

	if params.FilingRequirementID == "" {
		params.FilingRequirementID = uuid.New().String()
	}

	// Dedup key: (tenant_id, obligation_id, filing_type, filing_authority, submission_channel)
	const query = `
		INSERT INTO filing_requirements (
			filing_requirement_id, tenant_id, obligation_id, filing_type, filing_authority,
			submission_channel, filing_status, jurisdiction_id, period_key, due_date
		) VALUES ($1, $2, $3, $4, $5, $6, 'PENDING', NULLIF($7, '')::UUID, NULLIF($8, ''), $9)
		ON CONFLICT (tenant_id, obligation_id, filing_type, filing_authority, submission_channel)
		DO NOTHING
		RETURNING ` + filingRequirementColumns + `;`

	const lookupQuery = `
		SELECT ` + filingRequirementColumns + `
		FROM filing_requirements
		WHERE obligation_id = $1 AND tenant_id = $2
		  AND filing_type = $3 AND filing_authority = $4 AND submission_channel = $5;`

	var f *domain.FilingRequirement
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		var scanErr error
		f, scanErr = scanFilingRequirement(tx.QueryRow(ctx, query,
			params.FilingRequirementID, tenantID, params.ObligationID, params.FilingType,
			params.FilingAuthority, params.SubmissionChannel,
			params.JurisdictionID, params.PeriodKey, params.DueDate,
		))
		if scanErr == nil {
			return nil
		}
		if !errors.Is(scanErr, pgx.ErrNoRows) {
			if errors.Is(mapPgError(scanErr), domain.ErrInvalidIdentifier) {
				return domain.ErrInvalidIdentifier
			}
			s.log.Error("pg CreateFilingRequirement failed", zap.Error(scanErr))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
		}

		f, scanErr = scanFilingRequirement(tx.QueryRow(ctx, lookupQuery,
			params.ObligationID, tenantID, params.FilingType, params.FilingAuthority, params.SubmissionChannel))
		if scanErr != nil {
			s.log.Error("pg CreateFilingRequirement lookup existing failed", zap.Error(scanErr))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return f, nil
}

// ListFilingRequirements returns all filing requirements for an obligation.
func (s *PgStore) ListFilingRequirements(ctx context.Context, filter domain.ListFilingRequirementsFilter) ([]*domain.FilingRequirement, error) {
	obligationID := filter.ObligationID
	if _, err := s.FindObligationByID(ctx, obligationID); err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	offset := filter.Offset

	var queryBuilder strings.Builder
	queryBuilder.WriteString(`
		SELECT ` + filingRequirementColumns + `
		FROM filing_requirements
		WHERE obligation_id = $1 AND tenant_id = $2`)

	args := []any{obligationID, nil} // $2 is the tenant, bound inside the transaction
	argIdx := 3

	// Keyset continuation on the (created_at, id) pair the list is ordered by:
	// two separate "<" predicates skipped every row that was newer on one
	// column and older on the other.
	if filter.AfterCreatedAt != nil {
		queryBuilder.WriteString(fmt.Sprintf(" AND (created_at, filing_requirement_id) < ($%d, $%d::uuid)", argIdx, argIdx+1))
		args = append(args, *filter.AfterCreatedAt, filter.AfterID)
		argIdx += 2
	}

	queryBuilder.WriteString(fmt.Sprintf(" ORDER BY created_at DESC, filing_requirement_id DESC LIMIT $%d OFFSET $%d;", argIdx, argIdx+1))
	args = append(args, limit, offset)

	var results []*domain.FilingRequirement
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		args[1] = tenantID
		rows, qErr := tx.Query(ctx, queryBuilder.String(), args...)
		if qErr != nil {
			s.log.Error("pg ListFilingRequirements failed", zap.String("obligation_id", obligationID), zap.Error(qErr))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, qErr)
		}
		defer rows.Close()

		for rows.Next() {
			f, scanErr := scanFilingRequirement(rows)
			if scanErr != nil {
				s.log.Error("pg ListFilingRequirements scan failed", zap.Error(scanErr))
				return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
			}
			results = append(results, f)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			s.log.Error("pg ListFilingRequirements rows error", zap.Error(rowsErr))
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, rowsErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// TransitionOverdue transitions an obligation to OVERDUE status.
// Returns the updated obligation and whether a transition occurred.
// Uses expectedVersion=0 (no optimistic locking) as this is a system-driven transition.
func (s *PgStore) TransitionOverdue(ctx context.Context, obligationID string) (*domain.Obligation, bool, error) {
	return s.UpdateObligationStatus(ctx, obligationID, "OVERDUE", 0, "system:obligations-svc", "overdue-sweep:"+obligationID)
}

// OutboxEvent represents an event in the transactional outbox.
type OutboxEvent struct {
	OutboxID      string
	TenantID      string
	EventType     string
	EventPayload  []byte
	CorrelationID string
	Status        string
	Attempts      int
	CreatedAt     time.Time
}

// AddEventToOutbox adds an event to the outbox within the current tenant transaction.
// This should be called within the same transaction as the business data write.
func (s *PgStore) AddEventToOutbox(ctx context.Context, eventType, correlationID, legalEntityID, jurisdiction, actorID, key string, payload map[string]any) error {
	return s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		return insertOutboxEventTx(ctx, tx, tenantID, eventType, correlationID,
			legalEntityID, jurisdiction, actorID, payload)
	})
}

// GetPendingOutboxEvents retrieves pending events from the outbox for publishing.
func (s *PgStore) GetPendingOutboxEvents(ctx context.Context, limit int) ([]OutboxEvent, error) {
	if limit <= 0 {
		limit = 100
	}

	const query = `
		SELECT outbox_id, tenant_id, event_type, event_payload, correlation_id, status, attempts, created_at
		FROM event_outbox
		WHERE tenant_id = $1 AND status = 'PENDING'
		ORDER BY created_at ASC
		LIMIT $2;`

	var events []OutboxEvent
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		rows, qErr := tx.Query(ctx, query, tenantID, limit)
		if qErr != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, qErr)
		}
		defer rows.Close()
		for rows.Next() {
			var e OutboxEvent
			if scanErr := rows.Scan(&e.OutboxID, &e.TenantID, &e.EventType, &e.EventPayload, &e.CorrelationID, &e.Status, &e.Attempts, &e.CreatedAt); scanErr != nil {
				return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
			}
			events = append(events, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

// GetPendingOutboxEventsAllTenants is the relay's system read. It is
// separate from the tenant-scoped method so a tenant-facing caller can
// never accidentally receive another tenant's events.
func (s *PgStore) GetPendingOutboxEventsAllTenants(ctx context.Context, limit int) ([]OutboxEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.outbox_relay', 'true', true)"); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	const query = `
		SELECT outbox_id, tenant_id, event_type, event_payload, correlation_id, status, attempts, created_at
		FROM event_outbox
		WHERE status = 'PENDING'
		ORDER BY created_at ASC
		LIMIT $1;`
	rows, err := tx.Query(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	defer rows.Close()
	var events []OutboxEvent
	for rows.Next() {
		var e OutboxEvent
		if scanErr := rows.Scan(&e.OutboxID, &e.TenantID, &e.EventType, &e.EventPayload, &e.CorrelationID, &e.Status, &e.Attempts, &e.CreatedAt); scanErr != nil {
			return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	return events, tx.Commit(ctx)
}

// OutboxMaxAttempts is how many failed publishes park an event as FAILED. With
// the backoff below (2^n seconds, capped at 5 minutes) that is about 16 hours
// of continuous broker failure — long enough that a parked row means a real
// incident, which the failed gauge alerts on, not a blip.
const OutboxMaxAttempts = 200

// RelayOutbox claims up to limit due events, hands each to publish, and records
// the outcome in the same transaction. FOR UPDATE SKIP LOCKED means two relay
// replicas never claim the same row, so an event is not published twice by
// concurrent workers (at-least-once still holds across a crash between the
// publish and the commit). A failed publish is retried with exponential
// backoff; only OutboxMaxAttempts consecutive failures park it.
func (s *PgStore) RelayOutbox(ctx context.Context, limit int, publish func(ctx context.Context, e OutboxEvent) error) (published, failed int, err error) {
	return s.relay(ctx, DestinationKafka, limit, publish)
}

// relay claims due rows of one outbox destination (000016: KAFKA for events,
// WORKFLOW_CASE for escalation case requests) and records each outcome.
func (s *PgStore) relay(ctx context.Context, destination string, limit int, publish func(ctx context.Context, e OutboxEvent) error) (published, failed int, err error) {
	if limit <= 0 {
		limit = 100
	}
	err = s.withOutboxRelayTx(ctx, func(tx pgx.Tx) error {
		const claim = `
			SELECT outbox_id, tenant_id, event_type, event_payload, correlation_id, status, attempts, created_at
			FROM event_outbox
			WHERE status = 'PENDING' AND next_attempt_at <= NOW() AND destination = $2
			ORDER BY created_at ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED;`
		rows, qErr := tx.Query(ctx, claim, limit, destination)
		if qErr != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, qErr)
		}
		var batch []OutboxEvent
		for rows.Next() {
			var e OutboxEvent
			if scanErr := rows.Scan(&e.OutboxID, &e.TenantID, &e.EventType, &e.EventPayload, &e.CorrelationID, &e.Status, &e.Attempts, &e.CreatedAt); scanErr != nil {
				rows.Close()
				return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
			}
			batch = append(batch, e)
		}
		rows.Close()
		if rErr := rows.Err(); rErr != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, rErr)
		}

		const markPublished = `UPDATE event_outbox SET status = 'PUBLISHED', published_at = NOW(), last_error = NULL WHERE outbox_id = $1;`
		const markFailed = `
			UPDATE event_outbox
			SET attempts        = attempts + 1,
			    last_error      = $2,
			    next_attempt_at = NOW() + LEAST(POWER(2, LEAST(attempts, 16)), 300) * INTERVAL '1 second',
			    status          = CASE WHEN attempts + 1 >= $3 THEN 'FAILED' ELSE 'PENDING' END,
			    failed_at       = CASE WHEN attempts + 1 >= $3 THEN NOW() ELSE failed_at END
			WHERE outbox_id = $1;`
		const markParked = `
			UPDATE event_outbox
			SET attempts = attempts + 1, last_error = $2, status = 'FAILED', failed_at = NOW()
			WHERE outbox_id = $1;`
		for _, e := range batch {
			if pubErr := publish(ctx, e); pubErr != nil {
				failed++
				// A permanent failure (a malformed legal event, A10) is parked at once; the governed redrive replays it.
				if _, permanent := domain.PermanentReason(pubErr); permanent {
					if _, uErr := tx.Exec(ctx, markParked, e.OutboxID, pubErr.Error()); uErr != nil {
						return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, uErr)
					}
					continue
				}
				if _, uErr := tx.Exec(ctx, markFailed, e.OutboxID, pubErr.Error(), OutboxMaxAttempts); uErr != nil {
					return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, uErr)
				}
				continue
			}
			published++
			if _, uErr := tx.Exec(ctx, markPublished, e.OutboxID); uErr != nil {
				return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, uErr)
			}
		}
		return nil
	})
	return published, failed, err
}

// OutboxStats is what the alerting gauges read: undelivered events, parked
// events, and the age of the oldest undelivered one.
type OutboxStats struct {
	Pending             int
	Failed              int
	OldestPendingSecond float64
}

// GetOutboxStats reads OutboxStats across tenants (relay policy).
func (s *PgStore) GetOutboxStats(ctx context.Context) (OutboxStats, error) {
	var st OutboxStats
	err := s.withOutboxRelayTx(ctx, func(tx pgx.Tx) error {
		const q = `
			SELECT COUNT(*) FILTER (WHERE status = 'PENDING'),
			       COUNT(*) FILTER (WHERE status = 'FAILED'),
			       COALESCE(EXTRACT(EPOCH FROM NOW() - MIN(created_at) FILTER (WHERE status = 'PENDING')), 0)
			FROM event_outbox;`
		if qErr := tx.QueryRow(ctx, q).Scan(&st.Pending, &st.Failed, &st.OldestPendingSecond); qErr != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, qErr)
		}
		return nil
	})
	return st, err
}

// Parked (FAILED) rows are put back only by the governed redrive (outbox_redrive.go, migration 000024): authorized per
// legal entity, scoped, maker-checker for bulk, audited. The former unconditional requeue of every FAILED row of every
// tenant was removed: nothing called it and it bypassed all of that.

// MarkOutboxEventPublished marks an outbox event as successfully published.
func (s *PgStore) MarkOutboxEventPublished(ctx context.Context, outboxID string) error {
	const query = `
		UPDATE event_outbox
		SET status = 'PUBLISHED', published_at = NOW()
		WHERE outbox_id = $1;`
	return s.withOutboxRelayTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, query, outboxID); err != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		return nil
	})
}

// MarkOutboxEventFailed records a failed publish and schedules the retry with
// the same backoff and parking threshold as RelayOutbox.
func (s *PgStore) MarkOutboxEventFailed(ctx context.Context, outboxID string, errMsg string) error {
	const query = `
		UPDATE event_outbox
		SET attempts        = attempts + 1,
		    last_error      = $2,
		    next_attempt_at = NOW() + LEAST(POWER(2, LEAST(attempts, 16)), 300) * INTERVAL '1 second',
		    status          = CASE WHEN attempts + 1 >= $3 THEN 'FAILED' ELSE 'PENDING' END,
		    failed_at       = CASE WHEN attempts + 1 >= $3 THEN NOW() ELSE failed_at END
		WHERE outbox_id = $1;`
	return s.withOutboxRelayTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, query, outboxID, errMsg, OutboxMaxAttempts); err != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		return nil
	})
}

// FindOverdueObligations returns obligations that are OPEN or IN_PROGRESS
// and whose due_date has passed. If tenantID is empty, returns all
// obligations across all tenants (for scheduler).
func (s *PgStore) FindOverdueObligations(ctx context.Context, tenantID string) ([]*domain.Obligation, error) {
	now := time.Now().UTC()

	if tenantID != "" {
		// Use tenant-scoped transaction for single tenant
		var results []*domain.Obligation
		err := s.withTenantTx(ctx, func(tx pgx.Tx, _ string) error {
			const q = `
				SELECT ` + obligationColumns + `
				FROM obligations
				WHERE tenant_id = $1
				  AND obligation_status IN ('OPEN', 'IN_PROGRESS')
				  AND due_date < $2
				ORDER BY due_date ASC;`
			rows, qErr := tx.Query(ctx, q, tenantID, now)
			if qErr != nil {
				s.log.Error("pg FindOverdueObligations failed", zap.Error(qErr))
				return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, qErr)
			}
			defer rows.Close()

			for rows.Next() {
				o, scanErr := scanObligation(rows)
				if scanErr != nil {
					s.log.Error("pg FindOverdueObligations scan failed", zap.Error(scanErr))
					return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
				}
				results = append(results, o)
			}
			return rows.Err()
		})
		if err != nil {
			return nil, err
		}
		return results, nil
	}

	// Cross-tenant query (for scheduler) - no tenant scoping
	const crossTenantQuery = `
		SELECT ` + obligationColumns + `
		FROM obligations
		WHERE obligation_status IN ('OPEN', 'IN_PROGRESS')
		  AND due_date < $1
		ORDER BY tenant_id, due_date ASC;`

	// Under the overdue_sweep_select policy: a bare pool read sees nothing
	// under FORCE RLS (see GetTenantIDsWithObligations).
	var results []*domain.Obligation
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.overdue_sweep', 'true', true)"); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	rows, err := tx.Query(ctx, crossTenantQuery, now)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	defer rows.Close()

	for rows.Next() {
		o, scanErr := scanObligation(rows)
		if scanErr != nil {
			s.log.Error("pg FindOverdueObligations cross-tenant scan failed", zap.Error(scanErr))
			return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, scanErr)
		}
		results = append(results, o)
	}
	return results, rows.Err()
}

// GetTenantIDsWithObligations returns the tenants that have at least one
// OPEN or IN_PROGRESS obligation past its due date — the tenants the overdue
// sweep has work in.
//
// obligations is under FORCE RLS and the runtime role does not bypass it, so a
// bare pool read with no app.tenant_id sees no rows at all: the sweep used to
// find no tenants and transition nothing (it worked only as a superuser). The
// read runs under the SELECT-only overdue_sweep_select policy (000012); the
// transitions themselves run per tenant under the ordinary tenant policy.
func (s *PgStore) GetTenantIDsWithObligations(ctx context.Context) ([]string, error) {
	const query = `
		SELECT DISTINCT tenant_id::text
		FROM obligations
		WHERE obligation_status IN ('OPEN', 'IN_PROGRESS') AND due_date < NOW();`

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.overdue_sweep', 'true', true)"); err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	defer rows.Close()

	var tenantIDs []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		tenantIDs = append(tenantIDs, tid)
	}
	return tenantIDs, rows.Err()
}
