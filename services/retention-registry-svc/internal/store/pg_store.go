// Package store provides the PostgreSQL implementation of
// retention-registry-svc's persistence layer.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/retention-registry-svc/internal/domain"
	svcmiddleware "zoiko.io/retention-registry-svc/internal/middleware"
	"zoiko.io/retention-registry-svc/internal/outbox"
)

type Store interface {
	CreateRetentionPolicy(ctx context.Context, p *domain.RetentionPolicy, outboxEvents ...outbox.Event) error
	FindApplicableRetentionPolicy(ctx context.Context, recordClass string, jurisdictionCode, tenantID *string) (*domain.RetentionPolicy, error)
	ListRetentionPolicies(ctx context.Context, f domain.RetentionPolicyFilter) ([]domain.RetentionPolicy, error)

	CreateLegalHold(ctx context.Context, h *domain.LegalHold, outboxEvents ...outbox.Event) error
	ListLegalHolds(ctx context.Context, f domain.LegalHoldFilter) ([]domain.LegalHold, error)
	// FindLegalHoldByID takes the caller's verified tenant, not only an id —
	// see the implementation for what reading a hold discloses.
	FindLegalHoldByID(ctx context.Context, id, callerTenantID string) (*domain.LegalHold, error)
	ReleaseLegalHold(ctx context.Context, id, callerTenantID, releasedBy, releaseApprovedBy string, outboxEvents ...outbox.Event) (*domain.LegalHold, error)
	FindActiveHoldForScope(ctx context.Context, recordClass, tenantID, entityRef *string) (*domain.LegalHold, error)

	// Lifecycle, review and history (migration 000005).
	TransitionLegalHold(ctx context.Context, in domain.TransitionInput, correlationID string, outboxEvents ...outbox.Event) (*domain.LegalHold, error)
	ReviewLegalHold(ctx context.Context, in domain.ReviewInput, correlationID string, outboxEvents ...outbox.Event) (*domain.LegalHold, error)
	ListHoldEvents(ctx context.Context, id, callerTenantID string) ([]domain.HoldEvent, error)
	SummariseHolds(ctx context.Context, callerTenantID string, now time.Time) (*domain.HoldSummary, error)
	AddHoldTarget(ctx context.Context, in domain.AddTargetInput, correlationID string, outboxEvents ...outbox.Event) (*domain.HoldTarget, error)
	ListHoldTargets(ctx context.Context, holdID, callerTenantID string) (*domain.HoldCoverage, error)
	RecordTargetReceipt(ctx context.Context, in domain.ReceiptInput, correlationID string, outboxEvents ...outbox.Event) (*domain.HoldTarget, error)
	AmendLegalHold(ctx context.Context, in domain.AmendInput, correlationID string, outboxEvents ...outbox.Event) (*domain.LegalHold, error)

	Resolve(ctx context.Context, recordClass string, jurisdictionCode, tenantID, entityRef *string) (*domain.RetentionResolution, error)
}

type PgStore struct {
	pool *pgxpool.Pool
}

func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool}
}

// withTenant runs fn inside a transaction with app.tenant_id set from the
// request context, so migration 000002's policies have a value to enforce
// against.
//
// A transaction is required rather than incidental: set_config's third
// argument is is_local, and only a transaction-local setting is safe on a
// pooled connection. Setting it session-wide would leak one request's
// tenant into whichever request acquires that connection next.
//
// The tenant comes from context (set by middleware.TenantContext from a
// gateway-verified X-Tenant-Id) and never from a query parameter, which is
// where Resolve used to take it. It returns "" when absent, and "" is
// meaningful HERE rather than merely fail-closed: under migration 000002's
// policy, "" matches no tenant-specific row but still matches every
// tenant_id IS NULL row. That is the correct answer to a platform-level
// retention question — see the policy header for why hiding those rows
// would permit deletion of records under a platform-wide hold.
func (s *PgStore) withTenant(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback error discarded intentionally on commit path

	if _, err := tx.Exec(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", svcmiddleware.TenantFromContext(ctx),
	); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ── retention_policies ───────────────────────────────────────────────────────

const policyColumns = `
	retention_policy_id, record_class, jurisdiction_code, tenant_id,
	min_retention_days, max_retention_days, legal_regulatory_basis,
	source_rights_basis, privacy_basis, policy_status,
	effective_from, effective_to, created_at, created_by_principal_id`

func scanPolicy(row pgx.Row) (*domain.RetentionPolicy, error) {
	p := &domain.RetentionPolicy{}
	err := row.Scan(
		&p.RetentionPolicyID, &p.RecordClass, &p.JurisdictionCode, &p.TenantID,
		&p.MinRetentionDays, &p.MaxRetentionDays, &p.LegalRegulatoryBasis,
		&p.SourceRightsBasis, &p.PrivacyBasis, &p.PolicyStatus,
		&p.EffectiveFrom, &p.EffectiveTo, &p.CreatedAt, &p.CreatedByPrincipalID,
	)
	return p, err
}

func (s *PgStore) CreateRetentionPolicy(ctx context.Context, p *domain.RetentionPolicy, outboxEvents ...outbox.Event) error {
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO retention_policies (
				retention_policy_id, record_class, jurisdiction_code, tenant_id,
				min_retention_days, max_retention_days, legal_regulatory_basis,
				source_rights_basis, privacy_basis, effective_from, created_by_principal_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`, p.RetentionPolicyID, p.RecordClass, p.JurisdictionCode, p.TenantID,
			p.MinRetentionDays, p.MaxRetentionDays, p.LegalRegulatoryBasis,
			p.SourceRightsBasis, p.PrivacyBasis, p.EffectiveFrom, p.CreatedByPrincipalID,
		)
		if err != nil {
			return err
		}
		for _, oEvt := range outboxEvents {
			if err := outbox.Insert(ctx, tx, oEvt); err != nil {
				return fmt.Errorf("insert outbox event: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("insert retention policy: %w", err)
	}
	return nil
}

// FindApplicableRetentionPolicy returns the most specific ACTIVE policy
// compatible with the given record_class/jurisdiction/tenant — a stored
// row's jurisdiction_code/tenant_id of NULL always matches (broader), a
// non-NULL value must match exactly. Most-specific (most non-NULL
// dimensions) wins, tie-broken by most recent effective_from.
func (s *PgStore) FindApplicableRetentionPolicy(ctx context.Context, recordClass string, jurisdictionCode, tenantID *string) (*domain.RetentionPolicy, error) {
	const query = `
		SELECT ` + policyColumns + `
		FROM retention_policies
		WHERE record_class = $1
		  AND policy_status = 'ACTIVE'
		  AND (jurisdiction_code IS NULL OR jurisdiction_code = $2)
		  AND (tenant_id IS NULL OR tenant_id = $3::uuid)
		ORDER BY
			(jurisdiction_code IS NOT NULL)::int + (tenant_id IS NOT NULL)::int DESC,
			effective_from DESC
		LIMIT 1;`

	var p *domain.RetentionPolicy
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var scanErr error
		p, scanErr = scanPolicy(tx.QueryRow(ctx, query, recordClass, jurisdictionCode, tenantID))
		return scanErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find applicable retention policy: %w", err)
	}
	return p, nil
}

// ── legal_holds ───────────────────────────────────────────────────────────────

const holdColumns = `
	legal_hold_id, scope_description, custodians_objects, authority,
	record_class, tenant_id, entity_ref, hold_status,
	started_at, released_at, released_by_principal_id, release_approved_by_principal_id,
	created_at, created_by_principal_id,
	matter_ref, title, owner_principal_id, review_cadence_days, next_review_at, last_reviewed_at, revision, scope_revision,
	submitted_by_principal_id, submitted_at, approved_by_principal_id, approved_at, activated_at,
	release_requested_by_principal_id, release_requested_at, release_reason,
	voided_by_principal_id, voided_at, void_reason`

func scanHold(row pgx.Row) (*domain.LegalHold, error) {
	h := &domain.LegalHold{}
	var custodians []byte
	err := row.Scan(
		&h.LegalHoldID, &h.ScopeDescription, &custodians, &h.Authority,
		&h.RecordClass, &h.TenantID, &h.EntityRef, &h.HoldStatus,
		&h.StartedAt, &h.ReleasedAt, &h.ReleasedByPrincipalID, &h.ReleaseApprovedByPrincipalID,
		&h.CreatedAt, &h.CreatedByPrincipalID,
		&h.MatterRef, &h.Title, &h.OwnerPrincipalID, &h.ReviewCadenceDays, &h.NextReviewAt, &h.LastReviewedAt, &h.Revision, &h.ScopeRevision,
		&h.SubmittedByPrincipalID, &h.SubmittedAt, &h.ApprovedByPrincipalID, &h.ApprovedAt, &h.ActivatedAt,
		&h.ReleaseRequestedByPrincipalID, &h.ReleaseRequestedAt, &h.ReleaseReason,
		&h.VoidedByPrincipalID, &h.VoidedAt, &h.VoidReason,
	)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(custodians, &h.CustodiansObjects)
	h.Decorate(time.Now().UTC())
	return h, nil
}

func (s *PgStore) CreateLegalHold(ctx context.Context, h *domain.LegalHold, outboxEvents ...outbox.Event) error {
	custodians := h.CustodiansObjects
	if custodians == nil {
		custodians = []string{}
	}
	custodiansJSON, err := json.Marshal(custodians)
	if err != nil {
		return fmt.Errorf("marshal custodians_objects: %w", err)
	}
	// A platform-wide hold (tenant_id NULL) passes WITH CHECK for any
	// caller, and that is the SAFE direction of this asymmetry: an
	// unauthorized extra hold blocks a deletion, it never permits one. The
	// dangerous operation is release, and release is authz-gated against
	// the hold's own tenant. See migration 000002's header.
	err = s.withTenant(ctx, func(tx pgx.Tx) error {
		status := h.HoldStatus
		if status == "" {
			status = domain.HoldStatusActive
		}
		h.HoldStatus = status
		if h.Revision == 0 {
			h.Revision = 1
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO legal_holds (
				legal_hold_id, scope_description, custodians_objects, authority,
				record_class, tenant_id, entity_ref, created_by_principal_id,
				hold_status, matter_ref, title, owner_principal_id, review_cadence_days, next_review_at,
				activated_at, revision
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		`, h.LegalHoldID, h.ScopeDescription, custodiansJSON, h.Authority,
			h.RecordClass, h.TenantID, h.EntityRef, h.CreatedByPrincipalID,
			status, h.MatterRef, h.Title, h.OwnerPrincipalID, h.ReviewCadenceDays, h.NextReviewAt,
			h.ActivatedAt, h.Revision,
		)
		if err != nil {
			return err
		}
		eventType := "CREATED"
		if status == domain.HoldStatusActive {
			eventType = "CREATED_ACTIVE"
		}
		if err := insertHoldEvent(ctx, tx, h, eventType, h.CreatedByPrincipalID, correlationOf(outboxEvents), map[string]any{"status": status}); err != nil {
			return err
		}
		for _, oEvt := range outboxEvents {
			if err := outbox.Insert(ctx, tx, oEvt); err != nil {
				return fmt.Errorf("insert outbox event: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("insert legal hold: %w", err)
	}
	return nil
}

// FindLegalHoldByID returns one hold, scoped to the caller's verified tenant.
//
// THE TENANT PREDICATE IS THE POINT. This query was `WHERE legal_hold_id = $1`
// and the handler above it required no principal at all, so anything that could
// reach the port could read any hold in any tenant by id. What a hold discloses
// is not incidental: `authority` names the court or regulator that ordered the
// freeze, `scope_description` describes the matter, and `custodians_objects`
// lists the people and systems holding the evidence. That is the existence and
// subject of another tenant's legal proceeding.
//
// Platform-wide holds (tenant_id IS NULL) stay readable by every tenant, because
// they apply to every tenant — a caller unable to see the hold freezing its own
// records would conclude deletion was safe.
//
// A hold belonging to another tenant answers ErrLegalHoldNotFound rather than a
// forbidden, so a probe cannot confirm that an id exists.
//
// TWO GATES, AND NEITHER IS REDUNDANT. The tenant predicate is in the SQL and
// the read runs inside withTenant, so migration 000002's row-level-security
// policy applies too. The service connects as the least-privilege zoiko_app role
// (NOSUPERUSER, NOBYPASSRLS — see deployments/docker-compose.yml), so the policy
// is genuinely in force; the explicit predicate keeps the query correct on its
// own if RLS is ever bypassed (a different role, a pooler change). Either gate
// alone would leave the other as a single point of failure.
func (s *PgStore) FindLegalHoldByID(ctx context.Context, id, callerTenantID string) (*domain.LegalHold, error) {
	if callerTenantID == "" {
		return nil, domain.ErrTenantMissing
	}
	if _, err := uuid.Parse(id); err != nil {
		return nil, domain.ErrLegalHoldNotFound
	}

	const query = `
		SELECT ` + holdColumns + `
		FROM legal_holds
		WHERE legal_hold_id = $1
		  AND (tenant_id IS NULL OR tenant_id = $2::uuid);`

	var h *domain.LegalHold
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var scanErr error
		h, scanErr = scanHold(tx.QueryRow(ctx, query, id, callerTenantID))
		return scanErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrLegalHoldNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find legal hold: %w", err)
	}
	return h, nil
}

// ListRetentionPolicies is the register read. There was no list endpoint on this
// service at all, which is why the console had no way to show what retention
// rules a tenant is operating under — only to resolve one record class at a
// time, which answers a different question.
//
// Ordered newest-effective first: a reader wants the rule in force now at the
// top, and effective_from is the dimension that decides which that is.
func (s *PgStore) ListRetentionPolicies(ctx context.Context, f domain.RetentionPolicyFilter) ([]domain.RetentionPolicy, error) {
	if f.CallerTenantID == "" {
		return nil, domain.ErrTenantMissing
	}
	limit, offset, err := pageBounds(f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}

	const query = `
		SELECT ` + policyColumns + `
		FROM retention_policies
		WHERE (tenant_id IS NULL OR tenant_id = $1::uuid)
		  AND ($2 = '' OR record_class = $2)
		  AND ($3 = '' OR policy_status = $3)
		ORDER BY effective_from DESC, created_at DESC
		LIMIT $4 OFFSET $5;`

	// Runs through withTenant, same as every other method in this file, so
	// app.tenant_id is actually set for this query. This used to run on the
	// bare pool directly: the explicit WHERE clause above was already the
	// real, correct tenant filter (the handler's own doctrine — see this
	// file's comments elsewhere), but once RLS is genuinely enforced (see
	// deployments/docker-compose.yml's DATABASE_URL fix this pass) RLS's own
	// policy ALSO applies to every query against this table, and its
	// condition reads app.tenant_id, not this query's $1 parameter. With
	// app.tenant_id never set, RLS's own (tenant_id IS NULL OR tenant_id =
	// current_setting(...)) evaluated false for every tenant-scoped row,
	// silently hiding all of them behind the already-correct WHERE clause —
	// not a leak, the opposite: every tenant's register appeared empty.
	var out []domain.RetentionPolicy
	err = s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, queryErr := tx.Query(ctx, query, f.CallerTenantID, f.RecordClass, f.PolicyStatus, limit, offset)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()

		out = make([]domain.RetentionPolicy, 0)
		for rows.Next() {
			p, scanErr := scanPolicy(rows)
			if scanErr != nil {
				return fmt.Errorf("scan retention policy: %w", scanErr)
			}
			out = append(out, *p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list retention policies: %w", err)
	}
	return out, nil
}

// ListLegalHolds is the other half of the register.
//
// ACTIVE holds sort first regardless of date, because an active hold is the
// thing that blocks a deletion right now and a released one is history. Within
// each group, newest first.
func (s *PgStore) ListLegalHolds(ctx context.Context, f domain.LegalHoldFilter) ([]domain.LegalHold, error) {
	if f.CallerTenantID == "" {
		return nil, domain.ErrTenantMissing
	}
	limit, offset, err := pageBounds(f.Limit, f.Offset)
	if err != nil {
		return nil, err
	}

	const query = `
		SELECT ` + holdColumns + `
		FROM legal_holds
		WHERE (tenant_id IS NULL OR tenant_id = $1::uuid)
		  AND ($2 = '' OR hold_status = $2)
		  AND ($3 = '' OR record_class = $3)
		ORDER BY (hold_status IN ('ACTIVE','RELEASE_PENDING')) DESC, started_at DESC
		LIMIT $4 OFFSET $5;`

	// See ListRetentionPolicies's comment: must run through withTenant so
	// app.tenant_id is set before RLS evaluates its own policy on this query.
	var out []domain.LegalHold
	err = s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, queryErr := tx.Query(ctx, query, f.CallerTenantID, f.HoldStatus, f.RecordClass, limit, offset)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()

		out = make([]domain.LegalHold, 0)
		for rows.Next() {
			h, scanErr := scanHold(rows)
			if scanErr != nil {
				return fmt.Errorf("scan legal hold: %w", scanErr)
			}
			out = append(out, *h)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list legal holds: %w", err)
	}
	return out, nil
}

// pageBounds applies the estate's usual register limits. An out-of-range value
// is refused rather than clamped: a caller who asked for 5000 rows and silently
// received 500 would read a truncated register as a complete one.
func pageBounds(limit, offset int) (int, int, error) {
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 500 || offset < 0 {
		return 0, 0, domain.ErrInvalidFilter
	}
	return limit, offset, nil
}

// ReleaseLegalHold transitions a hold ACTIVE -> RELEASED, atomically, only
// from ACTIVE — same fail-closed WHERE-status pattern used throughout this
// codebase (ValidXTransitions-style single-transition check).
// ReleaseLegalHold transitions ACTIVE -> RELEASED for a hold in the caller's
// own tenant (or a platform-wide one).
//
// The handler already authorizes LEGAL_HOLD_RELEASE against the hold's own
// tenant, which is the real control and was correct before this change. The
// predicate here is belt-and-braces of the kind purchase-order-svc and
// general-ledger-svc adopted after real CI failures: the authorization check and
// the query that acts on the row should not be able to disagree about which
// tenant's row is being written. Releasing a hold unblocks deletion of records
// something ordered frozen, so this is a poor place to rely on one gate.
func (s *PgStore) ReleaseLegalHold(ctx context.Context, id, callerTenantID, releasedBy, releaseApprovedBy string, outboxEvents ...outbox.Event) (*domain.LegalHold, error) {
	var out *domain.LegalHold
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		h, err := lockHold(ctx, tx, id, callerTenantID)
		if err != nil {
			return err
		}
		if !domain.BlocksDisposal(h.HoldStatus) {
			return domain.ErrHoldNotActive
		}
		// A release that was requested by someone is decided by someone else, on both
		// the releasing principal and the named approver.
		if h.HoldStatus == domain.HoldStatusReleasePending && h.ReleaseRequestedByPrincipalID != nil &&
			(releasedBy == *h.ReleaseRequestedByPrincipalID || releaseApprovedBy == *h.ReleaseRequestedByPrincipalID) {
			return domain.ErrHoldSelfDecision
		}
		now := time.Now().UTC()
		from := h.HoldStatus
		h.HoldStatus = domain.HoldStatusReleased
		h.ReleasedAt, h.ReleasedByPrincipalID, h.ReleaseApprovedByPrincipalID = &now, &releasedBy, &releaseApprovedBy
		h.Revision++
		if _, err := tx.Exec(ctx, `
			UPDATE legal_holds
			SET hold_status = 'RELEASED', released_at = $2, released_by_principal_id = $3,
			    release_approved_by_principal_id = $4, revision = $5
			WHERE legal_hold_id = $1`, h.LegalHoldID, now, releasedBy, releaseApprovedBy, h.Revision); err != nil {
			return err
		}
		if err := insertHoldEvent(ctx, tx, h, "RELEASED", releasedBy, correlationOf(outboxEvents),
			map[string]any{"from": from, "release_approved_by": releaseApprovedBy}); err != nil {
			return err
		}
		for _, oEvt := range outboxEvents {
			if err := outbox.Insert(ctx, tx, oEvt); err != nil {
				return fmt.Errorf("insert outbox event: %w", err)
			}
		}
		h.Decorate(now)
		out = h
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrLegalHoldNotFound) || errors.Is(err, domain.ErrTenantMissing) ||
			errors.Is(err, domain.ErrHoldNotActive) || errors.Is(err, domain.ErrHoldSelfDecision) {
			return nil, err
		}
		return nil, fmt.Errorf("release legal hold: %w", err)
	}
	return out, nil
}

// FindActiveHoldForScope returns the most specific ACTIVE hold compatible
// with the given scope — same nullable-dimension matching as
// kill-switch-registry-svc's ResolveKillSwitch.
func (s *PgStore) FindActiveHoldForScope(ctx context.Context, recordClass, tenantID, entityRef *string) (*domain.LegalHold, error) {
	const query = `
		SELECT ` + holdColumns + `
		FROM legal_holds
		WHERE hold_status IN ('ACTIVE','RELEASE_PENDING')
		  AND (record_class IS NULL OR record_class = $1)
		  AND (tenant_id IS NULL OR tenant_id = $2::uuid)
		  AND (entity_ref IS NULL OR entity_ref = $3)
		ORDER BY
			(record_class IS NOT NULL)::int + (tenant_id IS NOT NULL)::int + (entity_ref IS NOT NULL)::int DESC,
			started_at DESC
		LIMIT 1;`

	var h *domain.LegalHold
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var scanErr error
		h, scanErr = scanHold(tx.QueryRow(ctx, query, recordClass, tenantID, entityRef))
		return scanErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find active hold for scope: %w", err)
	}
	return h, nil
}

// Resolve composes both independent findings doc7 §J1/§J3 requires before
// any deletion/export/migration: is there an active legal hold (checked
// first — a hold blocks regardless of what any policy says), and
// separately, what does the applicable retention policy say. Never
// collapsed into one boolean.
func (s *PgStore) Resolve(ctx context.Context, recordClass string, jurisdictionCode, tenantID, entityRef *string) (*domain.RetentionResolution, error) {
	hold, err := s.FindActiveHoldForScope(ctx, &recordClass, tenantID, entityRef)
	if err != nil {
		return nil, err
	}
	policy, err := s.FindApplicableRetentionPolicy(ctx, recordClass, jurisdictionCode, tenantID)
	if err != nil {
		return nil, err
	}
	return &domain.RetentionResolution{
		Blocked:          hold != nil,
		MatchedHold:      hold,
		ApplicablePolicy: policy,
	}, nil
}
