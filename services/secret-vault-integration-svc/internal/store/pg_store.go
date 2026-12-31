// Package store provides the PostgreSQL implementation of the secret
// policy, lease, and audit read/write model.
//
// This package is the ONLY layer that touches the database directly. No
// SQL appears in handlers or domain packages. It never touches the
// actual secret material — that lives behind internal/vault.VaultBackend,
// called from the handler layer, not from here.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/secret-vault-integration-svc/internal/domain"
)

// nilScopeUUID is the sentinel used in COALESCE() to make dedup/uniqueness
// constraints work across nullable tenant_id/legal_entity_id columns —
// mirrors policy-svc's handling of nullable scope columns.
const nilScopeUUID = "00000000-0000-0000-0000-000000000000"

// derefOrEmpty is used when passing a nullable tenant_id into withRLS: nil
// (global scope) becomes "", which app.tenant_id being set to never
// matches a real tenant_id, so it only ever satisfies a policy's
// "tenant_id IS NULL" branch — never grants access to a real tenant's row.
func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// LeaseListFilter narrows ListLeases. All fields optional, compose with AND.
type LeaseListFilter struct {
	RequestedByPrincipalID string
	SecretClass            string
	TenantID               *string
	From                   time.Time
	To                     time.Time
	Limit                  int
	Offset                 int
}

// AuditListFilter narrows ListAuditLog. Every field except TenantID is
// optional; they compose with AND.
type AuditListFilter struct {
	// TenantID is the caller's verified scope. This filter had no tenant field
	// at all, so the secret-access audit log was readable across tenants — the
	// handler now always sets it. A nil TenantID still means unfiltered, so it
	// must not be left unset by a new caller.
	TenantID               *string
	RequestedByPrincipalID string
	SecretPath             string
	EventType              string
	From                   time.Time
	To                     time.Time
	Limit                  int
	Offset                 int
}

// Store is the persistence interface for secret policies, versions,
// leases, and the audit log.
type Store interface {
	CreateSecretPolicy(ctx context.Context, params domain.CreateSecretPolicyParams) (*domain.SecretPolicy, bool, error)
	FindSecretPolicyByID(ctx context.Context, secretPolicyID string) (*domain.SecretPolicy, error)

	CreateSecretPolicyVersion(ctx context.Context, params domain.CreateSecretPolicyVersionParams) (*domain.SecretPolicyVersion, bool, error)
	FindSecretPolicyVersionByID(ctx context.Context, secretPolicyVersionID string) (*domain.SecretPolicyVersion, error)
	ActivateVersion(ctx context.Context, secretPolicyVersionID, actorID string) (*domain.SecretPolicyVersion, []*domain.SecretPolicyVersion, bool, error)
	ListVersionHistory(ctx context.Context, secretPolicyID, tenantID string) ([]*domain.SecretPolicyVersion, error)

	FindApplicableVersions(ctx context.Context, secretClass string, tenantID, legalEntityID *string) ([]*domain.ApplicableSecretPolicyVersion, error)
	FindApplicableVersionByPath(ctx context.Context, secretPath string, tenantID, legalEntityID *string) (*domain.ApplicableSecretPolicyVersion, error)

	CreateLease(ctx context.Context, params domain.CreateLeaseParams) (*domain.SecretLease, bool, error)
	FindLeaseByID(ctx context.Context, leaseID, tenantID string) (*domain.SecretLease, error)
	ListLeases(ctx context.Context, filter LeaseListFilter) ([]*domain.SecretLease, error)
	RevokeLease(ctx context.Context, leaseID, tenantID string) (*domain.SecretLease, bool, error)
	RevokeLeasesBySecretPath(ctx context.Context, secretPath string) ([]*domain.SecretLease, error)

	RecordAuditEntry(ctx context.Context, params domain.RecordAuditEntryParams) (*domain.SecretAccessAuditLog, error)
	FindAuditEntryByRotationRequestID(ctx context.Context, requestID string) (*domain.SecretAccessAuditLog, error)
	ListAuditLog(ctx context.Context, filter AuditListFilter) ([]*domain.SecretAccessAuditLog, error)

	CreateSharedSecretException(ctx context.Context, params domain.SharedSecretException) (*domain.SharedSecretException, bool, error)
	FindSharedSecretExceptionByID(ctx context.Context, exceptionID, tenantID string) (*domain.SharedSecretException, error)
	ListSharedSecretExceptions(ctx context.Context, filter domain.ListSharedSecretExceptionsFilter) ([]*domain.SharedSecretException, error)
	RevokeSharedSecretException(ctx context.Context, exceptionID, tenantID, actorID string) (*domain.SharedSecretException, bool, error)

	UpsertRotationSchedule(ctx context.Context, secretPolicyVersionID string, intervalSeconds int, nextRotationAt time.Time) error
	ListDueRotations(ctx context.Context, now time.Time) ([]*domain.DueRotation, error)
	UpdateRotationSchedule(ctx context.Context, secretPolicyVersionID string, nextRotationAt time.Time) error
	ClaimDueRotation(ctx context.Context, secretPolicyVersionID string, listedNext, claimUntil time.Time) (bool, error)
}

// PgStore implements Store against a PostgreSQL cluster via pgxpool.
type PgStore struct {
	pool *pgxpool.Pool
	log  *zap.Logger
}

// New returns an open PgStore. Caller must call pool.Close() when done.
func New(pool *pgxpool.Pool, log *zap.Logger) *PgStore {
	return &PgStore{pool: pool, log: log}
}

// withRLS runs fn inside a transaction with app.tenant_id set for the
// session, so the tenant_isolation_policy on secret_policy_versions,
// secret_leases, and secret_access_audit_log has a value to enforce
// against. Mirrors tenant-entity-registry-svc's PgStore.withRLS. An empty
// tenantID is valid — it means "no specific tenant" and only ever matches
// rows whose own tenant_id is NULL (global scope), never a real tenant's
// rows, which is the correct behavior for a write recording no tenant.
func (s *PgStore) withRLS(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback error discarded intentionally on commit path

	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("set_config app.tenant_id: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// withPlatformScope runs fn inside a transaction flagged as platform-scope,
// which the RLS policy treats as visible/writable regardless of tenant_id.
// This is NOT a superuser-style universal bypass: it is only ever set by
// handler code paths that have already required platform-level
// authorization for the action being performed (SECRET_POLICY_VERSION_
// ACTIVATE, SECRET_ROTATE — both checked with an empty entity, which
// resolves to platform scope, per PutSecretMaterial's documented
// reasoning). A caller who is only tenant-authorized never reaches this
// path. Kept as an explicit, auditable session flag rather than a
// role-level RLS exemption, so "this connection is acting with platform
// authority right now" is never silent.
func (s *PgStore) withPlatformScope(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback error discarded intentionally on commit path

	if _, err := tx.Exec(ctx, "SELECT set_config('app.platform_scope', 'true', true)"); err != nil {
		return fmt.Errorf("set_config app.platform_scope: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ── secret_policies ──────────────────────────────────────────────────────────

const secretPolicyColumns = `
	secret_policy_id,
	secret_class,
	secret_path,
	created_at,
	created_by_principal_id,
	data_classification`

func scanSecretPolicy(row pgx.Row) (*domain.SecretPolicy, error) {
	p := &domain.SecretPolicy{}
	err := row.Scan(&p.SecretPolicyID, &p.SecretClass, &p.SecretPath, &p.CreatedAt, &p.CreatedByPrincipalID, &p.DataClassification)
	return p, err
}

// FindSecretPolicyByID looks up a secret policy by its UUID primary key.
func (s *PgStore) FindSecretPolicyByID(ctx context.Context, secretPolicyID string) (*domain.SecretPolicy, error) {
	const query = `SELECT ` + secretPolicyColumns + ` FROM secret_policies WHERE secret_policy_id = $1;`
	p, err := scanSecretPolicy(s.pool.QueryRow(ctx, query, secretPolicyID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrSecretPolicyNotFound
		}
		s.log.Error("pg FindSecretPolicyByID failed", zap.String("secret_policy_id", secretPolicyID), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return p, nil
}

// findSecretPolicyByPath looks up a secret policy by its unique secret_path.
func (s *PgStore) findSecretPolicyByPath(ctx context.Context, secretPath string) (*domain.SecretPolicy, error) {
	const query = `SELECT ` + secretPolicyColumns + ` FROM secret_policies WHERE secret_path = $1;`
	p, err := scanSecretPolicy(s.pool.QueryRow(ctx, query, secretPath))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrSecretPolicyNotFound
		}
		s.log.Error("pg findSecretPolicyByPath failed", zap.String("secret_path", secretPath), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return p, nil
}

// CreateSecretPolicy inserts a new secret policy or returns the existing
// one on dedup match (secret_path is the unique key — context.md §7.1).
// secret_policy_id is always server-generated (DEFAULT gen_random_uuid())
// — CreateSecretPolicyParams.SecretPolicyID exists for API symmetry with
// the other Create*Params structs in this repo but is not wired to a
// caller-suppliable value here; passing an empty string into a UUID
// column would fail, not silently succeed, so this is deliberately never
// referenced in the INSERT below.
func (s *PgStore) CreateSecretPolicy(ctx context.Context, params domain.CreateSecretPolicyParams) (*domain.SecretPolicy, bool, error) {
	classificationStr := params.DataClassification
	if classificationStr == "" {
		classificationStr = "RESTRICTED"
	}

	const query = `
		INSERT INTO secret_policies (secret_class, secret_path, created_by_principal_id, data_classification)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (secret_path)
		DO NOTHING
		RETURNING ` + secretPolicyColumns + `;`

	p, err := scanSecretPolicy(s.pool.QueryRow(ctx, query, params.SecretClass, params.SecretPath, params.CreatedByPrincipalID, classificationStr))
	if err == nil {
		return p, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		s.log.Error("pg CreateSecretPolicy failed", zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	existing, err := s.findSecretPolicyByPath(ctx, params.SecretPath)
	if err != nil {
		return nil, false, err
	}
	if existing.SecretClass != params.SecretClass {
		s.log.Warn("secret policy dedup match but secret_class mismatch (409 conflict)",
			zap.String("existing_id", existing.SecretPolicyID),
		)
		return nil, false, domain.ErrConflict
	}
	return existing, false, nil
}

// ── secret_policy_versions ───────────────────────────────────────────────────

const secretPolicyVersionColumns = `
	secret_policy_version_id,
	secret_policy_id,
	tenant_id,
	legal_entity_id,
	allowed_workload_ids,
	max_lease_duration_seconds,
	effective_from,
	effective_to,
	version_status,
	created_at,
	created_by_principal_id,
	record_version`

func scanSecretPolicyVersion(row pgx.Row) (*domain.SecretPolicyVersion, error) {
	v := &domain.SecretPolicyVersion{}
	err := row.Scan(
		&v.SecretPolicyVersionID, &v.SecretPolicyID, &v.TenantID, &v.LegalEntityID,
		&v.AllowedWorkloadIDs, &v.MaxLeaseDurationSeconds, &v.EffectiveFrom, &v.EffectiveTo,
		&v.VersionStatus, &v.CreatedAt, &v.CreatedByPrincipalID, &v.RecordVersion,
	)
	return v, err
}

// FindSecretPolicyVersionByID looks up a version by its UUID primary key.
// Only ever called from ActivateVersion's handler, which requires
// SECRET_POLICY_VERSION_ACTIVATE — a platform-scoped action — so this
// deliberately looks across every tenant's versions, not just one.
func (s *PgStore) FindSecretPolicyVersionByID(ctx context.Context, secretPolicyVersionID string) (*domain.SecretPolicyVersion, error) {
	const query = `SELECT ` + secretPolicyVersionColumns + ` FROM secret_policy_versions WHERE secret_policy_version_id = $1;`
	var v *domain.SecretPolicyVersion
	err := s.withPlatformScope(ctx, func(tx pgx.Tx) error {
		var scanErr error
		v, scanErr = scanSecretPolicyVersion(tx.QueryRow(ctx, query, secretPolicyVersionID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrSecretPolicyVersionNotFound
		}
		s.log.Error("pg FindSecretPolicyVersionByID failed", zap.String("secret_policy_version_id", secretPolicyVersionID), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return v, nil
}

// CreateSecretPolicyVersion inserts a new DRAFT version idempotently. It
// first validates the parent policy exists — mirrors policy-svc's
// CreatePolicyVersion validating the parent policy before inserting.
// secret_policy_version_id is always server-generated (DEFAULT
// gen_random_uuid()) — same reasoning as CreateSecretPolicy above; an
// empty CreateSecretPolicyVersionParams.SecretPolicyVersionID must never
// be passed into the UUID column.
func (s *PgStore) CreateSecretPolicyVersion(ctx context.Context, params domain.CreateSecretPolicyVersionParams) (*domain.SecretPolicyVersion, bool, error) {
	if _, err := s.FindSecretPolicyByID(ctx, params.SecretPolicyID); err != nil {
		return nil, false, err
	}

	if len(params.AllowedWorkloadIDs) == 0 {
		params.AllowedWorkloadIDs = []byte(`[]`)
	}

	const query = `
		INSERT INTO secret_policy_versions (
			secret_policy_id, tenant_id, legal_entity_id,
			allowed_workload_ids, max_lease_duration_seconds, effective_from, effective_to,
			version_status, created_by_principal_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'DRAFT', $8)
		ON CONFLICT (
			secret_policy_id,
			COALESCE(tenant_id, '` + nilScopeUUID + `'::UUID),
			COALESCE(legal_entity_id, '` + nilScopeUUID + `'::UUID),
			effective_from
		)
		DO NOTHING
		RETURNING ` + secretPolicyVersionColumns + `;`

	const lookupQuery = `
		SELECT ` + secretPolicyVersionColumns + `
		FROM secret_policy_versions
		WHERE secret_policy_id = $1
		  AND COALESCE(tenant_id, '` + nilScopeUUID + `'::UUID) = COALESCE($2::uuid, '` + nilScopeUUID + `'::UUID)
		  AND COALESCE(legal_entity_id, '` + nilScopeUUID + `'::UUID) = COALESCE($3::uuid, '` + nilScopeUUID + `'::UUID)
		  AND effective_from = $4;`

	var result *domain.SecretPolicyVersion
	var created bool
	err := s.withRLS(ctx, derefOrEmpty(params.TenantID), func(tx pgx.Tx) error {
		v, err := scanSecretPolicyVersion(tx.QueryRow(ctx, query,
			params.SecretPolicyID, params.TenantID, params.LegalEntityID,
			params.AllowedWorkloadIDs, params.MaxLeaseDurationSeconds, params.EffectiveFrom, params.EffectiveTo,
			params.CreatedByPrincipalID,
		))
		if err == nil {
			result, created = v, true
			if params.RotationIntervalSeconds > 0 {
				const scheduleQuery = `
					INSERT INTO secret_rotation_schedules
						(secret_policy_version_id, interval_seconds, next_rotation_at)
					VALUES ($1, $2, $3)
					ON CONFLICT (secret_policy_version_id) DO NOTHING;`
				if _, err := tx.Exec(ctx, scheduleQuery, v.SecretPolicyVersionID, params.RotationIntervalSeconds, time.Now().Add(time.Duration(params.RotationIntervalSeconds)*time.Second)); err != nil {
					return err
				}
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		existing, err := scanSecretPolicyVersion(tx.QueryRow(ctx, lookupQuery, params.SecretPolicyID, params.TenantID, params.LegalEntityID, params.EffectiveFrom))
		if err != nil {
			return err
		}
		if !jsonEqual(existing.AllowedWorkloadIDs, params.AllowedWorkloadIDs) || existing.MaxLeaseDurationSeconds != params.MaxLeaseDurationSeconds {
			s.log.Warn("secret policy version dedup match but payload mismatch (409 conflict)",
				zap.String("existing_id", existing.SecretPolicyVersionID),
			)
			return domain.ErrConflict
		}
		result, created = existing, false
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return nil, false, domain.ErrConflict
		}
		s.log.Error("pg CreateSecretPolicyVersion failed", zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return result, created, nil
}

// ListVersionHistory returns all versions for a secret policy visible to
// the caller's tenant (global versions plus that tenant's own), newest
// first. Previously took no tenant at all: any authenticated caller could
// list every tenant's allowed_workload_ids and lease-duration limits for
// a policy, which is provisioning data about who may broker the secret,
// not something a read endpoint should hand out platform-wide by default.
func (s *PgStore) ListVersionHistory(ctx context.Context, secretPolicyID, tenantID string) ([]*domain.SecretPolicyVersion, error) {
	if _, err := s.FindSecretPolicyByID(ctx, secretPolicyID); err != nil {
		return nil, err
	}

	const query = `
		SELECT ` + secretPolicyVersionColumns + `
		FROM secret_policy_versions
		WHERE secret_policy_id = $1
		  AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid)
		ORDER BY effective_from DESC, created_at DESC;`

	var results []*domain.SecretPolicyVersion
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, secretPolicyID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			v, scanErr := scanSecretPolicyVersion(rows)
			if scanErr != nil {
				return scanErr
			}
			results = append(results, v)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListVersionHistory failed", zap.String("secret_policy_id", secretPolicyID), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return results, nil
}

// queryRower is satisfied by both *pgxpool.Pool and pgx.Tx.
type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// transitionVersionStatus is the generic, caller-parameterized transition
// primitive — mirrors policy-svc's TransitionRuleStatus-derived helper
// exactly: the caller supplies allowedPriors, this just enforces them
// atomically.
func transitionVersionStatus(ctx context.Context, q queryRower, secretPolicyVersionID, newStatus string, allowedPriors []string) (*domain.SecretPolicyVersion, error) {
	const query = `
		UPDATE secret_policy_versions
		SET version_status = $1, record_version = record_version + 1
		WHERE secret_policy_version_id = $2 AND version_status = ANY($3::text[])
		RETURNING ` + secretPolicyVersionColumns + `;`

	row := q.QueryRow(ctx, query, newStatus, secretPolicyVersionID, allowedPriors)
	return scanSecretPolicyVersion(row)
}

// ActivateVersion transitions a DRAFT version to ACTIVE, atomically
// superseding whatever version was previously ACTIVE in the same
// (secret_policy_id, tenant_id, legal_entity_id) scope. Identical shape
// to policy-svc's ActivateVersion.
func (s *PgStore) ActivateVersion(ctx context.Context, secretPolicyVersionID, actorID string) (version *domain.SecretPolicyVersion, superseded []*domain.SecretPolicyVersion, transitioned bool, err error) {
	target, err := s.FindSecretPolicyVersionByID(ctx, secretPolicyVersionID)
	if err != nil {
		return nil, nil, false, err
	}
	if target.VersionStatus == "ACTIVE" {
		return target, nil, false, nil
	}

	var tx pgx.Tx
	tx, err = s.pool.Begin(ctx)
	if err != nil {
		s.log.Error("pg ActivateVersion: begin tx failed", zap.Error(err))
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Platform-scoped, same reasoning as FindSecretPolicyVersionByID above:
	// activation may supersede a version in ANY tenant's scope, not just
	// the caller's own (there usually isn't one — this is an admin action).
	if _, err = tx.Exec(ctx, "SELECT set_config('app.platform_scope', 'true', true)"); err != nil {
		return nil, nil, false, fmt.Errorf("set_config app.platform_scope: %w", err)
	}

	const supersedeQuery = `
		UPDATE secret_policy_versions
		SET version_status = 'SUPERSEDED', record_version = record_version + 1
		WHERE secret_policy_id = $1
		  AND COALESCE(tenant_id, '` + nilScopeUUID + `'::UUID) = COALESCE($2::uuid, '` + nilScopeUUID + `'::UUID)
		  AND COALESCE(legal_entity_id, '` + nilScopeUUID + `'::UUID) = COALESCE($3::uuid, '` + nilScopeUUID + `'::UUID)
		  AND version_status = 'ACTIVE'
		  AND secret_policy_version_id != $4
		RETURNING ` + secretPolicyVersionColumns + `;`

	rows, err := tx.Query(ctx, supersedeQuery, target.SecretPolicyID, target.TenantID, target.LegalEntityID, secretPolicyVersionID)
	if err != nil {
		s.log.Error("pg ActivateVersion: supersede failed", zap.Error(err))
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	for rows.Next() {
		v, scanErr := scanSecretPolicyVersion(rows)
		if scanErr != nil {
			rows.Close()
			return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, scanErr)
		}
		superseded = append(superseded, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	activated, err := transitionVersionStatus(ctx, tx, secretPolicyVersionID, "ACTIVE", []string{"DRAFT"})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, false, domain.ErrInvalidTransition
		}
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return activated, superseded, true, nil
}

// ── evaluation support ───────────────────────────────────────────────────────

// applicableVersionQuery is shared by FindApplicableVersions (by class)
// and FindApplicableVersionByPath (by path) — same scope-precedence
// ordering, different WHERE predicate on which column identifies the
// policy.
//
// The rotation schedule rides along through a LEFT JOIN: a version without
// one answers NULLs. The schedule table has no tenant column of its own, but it
// is reached only through a version the caller's RLS scope already admits.
const applicableVersionColumns = `
	spv.secret_policy_version_id, spv.secret_policy_id, spv.tenant_id, spv.legal_entity_id,
	spv.allowed_workload_ids, spv.max_lease_duration_seconds, spv.effective_from, spv.effective_to,
	spv.version_status, spv.created_at, spv.created_by_principal_id, sp.secret_class, sp.secret_path,
	rs.interval_seconds, rs.next_rotation_at`

const applicableVersionFrom = `
		FROM secret_policy_versions spv
		JOIN secret_policies sp ON sp.secret_policy_id = spv.secret_policy_id
		LEFT JOIN secret_rotation_schedules rs ON rs.secret_policy_version_id = spv.secret_policy_version_id`

func scanApplicableVersion(row pgx.Row) (*domain.ApplicableSecretPolicyVersion, error) {
	v := &domain.ApplicableSecretPolicyVersion{}
	err := row.Scan(
		&v.SecretPolicyVersionID, &v.SecretPolicyID, &v.TenantID, &v.LegalEntityID,
		&v.AllowedWorkloadIDs, &v.MaxLeaseDurationSeconds, &v.EffectiveFrom, &v.EffectiveTo,
		&v.VersionStatus, &v.CreatedAt, &v.CreatedByPrincipalID, &v.SecretClass, &v.SecretPath,
		&v.RotationIntervalSeconds, &v.NextRotationAt,
	)
	return v, err
}

// FindApplicableVersions returns every ACTIVE version of the given
// secret_class whose scope is compatible with (tenantID, legalEntityID),
// most-specific-scope first — identical precedence rule to policy-svc's
// FindApplicableVersions.
func (s *PgStore) FindApplicableVersions(ctx context.Context, secretClass string, tenantID, legalEntityID *string) ([]*domain.ApplicableSecretPolicyVersion, error) {
	const query = `
		SELECT ` + applicableVersionColumns + applicableVersionFrom + `
		WHERE sp.secret_class = $1
		  AND spv.version_status = 'ACTIVE'
		  AND (spv.tenant_id IS NULL OR spv.tenant_id = $2::uuid)
		  AND (spv.legal_entity_id IS NULL OR spv.legal_entity_id = $3::uuid)
		ORDER BY
			(CASE WHEN spv.tenant_id IS NOT NULL THEN 1 ELSE 0 END
			 + CASE WHEN spv.legal_entity_id IS NOT NULL THEN 1 ELSE 0 END) DESC,
			spv.effective_from DESC;`

	var results []*domain.ApplicableSecretPolicyVersion
	err := s.withRLS(ctx, derefOrEmpty(tenantID), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, secretClass, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			v, scanErr := scanApplicableVersion(rows)
			if scanErr != nil {
				return scanErr
			}
			results = append(results, v)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg FindApplicableVersions failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return results, nil
}

// FindApplicableVersionByPath is the broker's own lookup (context.md
// §7.2's correction): resolves by the policy's unique secret_path rather
// than secret_class+scope, since class+scope alone cannot identify which
// of potentially several same-class secrets is being requested. Returns
// the single most-specific-scope match, or domain.ErrSecretPolicyNotFound
// if no policy is registered for that path at all, or
// domain.ErrSecretPolicyVersionNotFound if a policy exists but has no
// ACTIVE version for this scope.
func (s *PgStore) FindApplicableVersionByPath(ctx context.Context, secretPath string, tenantID, legalEntityID *string) (*domain.ApplicableSecretPolicyVersion, error) {
	if _, err := s.findSecretPolicyByPath(ctx, secretPath); err != nil {
		return nil, err
	}

	const query = `
		SELECT ` + applicableVersionColumns + applicableVersionFrom + `
		WHERE sp.secret_path = $1
		  AND spv.version_status = 'ACTIVE'
		  AND (spv.tenant_id IS NULL OR spv.tenant_id = $2::uuid)
		  AND (spv.legal_entity_id IS NULL OR spv.legal_entity_id = $3::uuid)
		ORDER BY
			(CASE WHEN spv.tenant_id IS NOT NULL THEN 1 ELSE 0 END
			 + CASE WHEN spv.legal_entity_id IS NOT NULL THEN 1 ELSE 0 END) DESC,
			spv.effective_from DESC
		LIMIT 1;`

	var v *domain.ApplicableSecretPolicyVersion
	err := s.withRLS(ctx, derefOrEmpty(tenantID), func(tx pgx.Tx) error {
		var scanErr error
		v, scanErr = scanApplicableVersion(tx.QueryRow(ctx, query, secretPath, tenantID, legalEntityID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrSecretPolicyVersionNotFound
		}
		s.log.Error("pg FindApplicableVersionByPath failed", zap.String("secret_path", secretPath), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return v, nil
}

// jsonEqual compares two JSON payloads structurally rather than
// byte-for-byte — Postgres re-serialises JSONB with its own whitespace
// conventions (policy-svc precedent, context.md).
func jsonEqual(a, b []byte) bool {
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// ── secret_leases ────────────────────────────────────────────────────────────

const secretLeaseColumns = `
	lease_id,
	request_id,
	secret_policy_version_id,
	secret_class,
	secret_path,
	requested_by_principal_id,
	tenant_id,
	legal_entity_id,
	status,
	granted_at,
	expires_at,
	revoked_at,
	correlation_id,
	created_at,
	record_version`

// secretLeaseReadColumns is secretLeaseColumns with one difference: status
// is computed at read time rather than trusted verbatim from the stored
// column. context.md §7.1: EXPIRED is a computed read (status = 'GRANTED'
// AND expires_at < NOW()), deliberately never a background job flipping
// rows. Use this column set for every path that reports a lease's status
// back to a caller (FindLeaseByID, findLeaseByRequestID, ListLeases); use
// the raw secretLeaseColumns for INSERT/UPDATE RETURNING clauses, where
// the row was just written and its stored status is by definition current.
const secretLeaseReadColumns = `
	lease_id,
	request_id,
	secret_policy_version_id,
	secret_class,
	secret_path,
	requested_by_principal_id,
	tenant_id,
	legal_entity_id,
	CASE WHEN status = 'GRANTED' AND expires_at < NOW() THEN 'EXPIRED' ELSE status END,
	granted_at,
	expires_at,
	revoked_at,
	correlation_id,
	created_at,
	record_version`

func scanSecretLease(row pgx.Row) (*domain.SecretLease, error) {
	l := &domain.SecretLease{}
	err := row.Scan(
		&l.LeaseID, &l.RequestID, &l.SecretPolicyVersionID, &l.SecretClass, &l.SecretPath,
		&l.RequestedByPrincipalID, &l.TenantID, &l.LegalEntityID, &l.Status,
		&l.GrantedAt, &l.ExpiresAt, &l.RevokedAt, &l.CorrelationID, &l.CreatedAt, &l.RecordVersion,
	)
	return l, err
}

// CreateLease inserts a new granted lease, idempotent on request_id —
// mirrors governance-decision-log-svc's Insert dedup exactly
// (ON CONFLICT DO NOTHING, never a prior SELECT-EXISTS check).
func (s *PgStore) CreateLease(ctx context.Context, params domain.CreateLeaseParams) (*domain.SecretLease, bool, error) {
	const insertQuery = `
		INSERT INTO secret_leases (
			request_id, secret_policy_version_id, secret_class, secret_path,
			requested_by_principal_id, tenant_id, legal_entity_id, expires_at, correlation_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (request_id) DO NOTHING
		RETURNING ` + secretLeaseColumns + `;`
	const lookupQuery = `SELECT ` + secretLeaseReadColumns + ` FROM secret_leases WHERE request_id = $1;`

	var result *domain.SecretLease
	var created bool
	err := s.withRLS(ctx, derefOrEmpty(params.TenantID), func(tx pgx.Tx) error {
		l, err := scanSecretLease(tx.QueryRow(ctx, insertQuery,
			params.RequestID, params.SecretPolicyVersionID, params.SecretClass, params.SecretPath,
			params.RequestedByPrincipalID, params.TenantID, params.LegalEntityID, params.ExpiresAt, params.CorrelationID,
		))
		if err == nil {
			result, created = l, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		existing, err := scanSecretLease(tx.QueryRow(ctx, lookupQuery, params.RequestID))
		if err != nil {
			return err
		}
		result, created = existing, false
		return nil
	})
	if err != nil {
		s.log.Error("pg CreateLease failed", zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return result, created, nil
}

// FindLeaseByID retrieves a single lease record, scoped to the caller's
// tenant (global-scope leases, if any, are always visible too). Status
// reflects the computed EXPIRED read (secretLeaseReadColumns), not just
// the stored GRANTED/REVOKED value. Callers already re-check
// lease.TenantID against their verified scope before acting (see
// handler.refuseForeignRow) — this predicate is the DB-level backstop for
// that same check, not a replacement for it.
func (s *PgStore) FindLeaseByID(ctx context.Context, leaseID, tenantID string) (*domain.SecretLease, error) {
	const query = `
		SELECT ` + secretLeaseReadColumns + `
		FROM secret_leases
		WHERE lease_id = $1
		  AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid)`
	var l *domain.SecretLease
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		l, scanErr = scanSecretLease(tx.QueryRow(ctx, query, leaseID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrLeaseNotFound
		}
		s.log.Error("pg FindLeaseByID failed", zap.String("lease_id", leaseID), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return l, nil
}

// ListLeases returns a paginated, optionally-filtered slice of leases,
// newest first. Mirrors governance-decision-log-svc's List exactly,
// including its pagination defaults.
func (s *PgStore) ListLeases(ctx context.Context, filter LeaseListFilter) ([]*domain.SecretLease, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	args := []any{}
	conditions := []string{}
	argIdx := 1
	addCond := func(cond string, val any) {
		conditions = append(conditions, fmt.Sprintf(cond, argIdx))
		args = append(args, val)
		argIdx++
	}

	if filter.RequestedByPrincipalID != "" {
		addCond("requested_by_principal_id = $%d", filter.RequestedByPrincipalID)
	}
	if filter.SecretClass != "" {
		addCond("secret_class = $%d", filter.SecretClass)
	}
	if filter.TenantID != nil {
		addCond("tenant_id = $%d", *filter.TenantID)
	}
	if !filter.From.IsZero() {
		addCond("granted_at >= $%d", filter.From)
	}
	if !filter.To.IsZero() {
		addCond("granted_at <= $%d", filter.To)
	}

	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM secret_leases
		%s
		ORDER BY granted_at DESC
		LIMIT $%d OFFSET $%d`,
		secretLeaseReadColumns, where, argIdx, argIdx+1,
	)
	args = append(args, limit, filter.Offset)

	var results []*domain.SecretLease
	err := s.withRLS(ctx, derefOrEmpty(filter.TenantID), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			l, scanErr := scanSecretLease(rows)
			if scanErr != nil {
				return scanErr
			}
			results = append(results, l)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListLeases failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return results, nil
}

// RevokeLease transitions a single lease GRANTED -> REVOKED. Idempotent:
// revoking an already-REVOKED lease returns it unchanged with
// transitioned=false. Returns domain.ErrInvalidTransition for any other
// status (EXPIRED — nothing to revoke).
func (s *PgStore) RevokeLease(ctx context.Context, leaseID, tenantID string) (*domain.SecretLease, bool, error) {
	current, err := s.FindLeaseByID(ctx, leaseID, tenantID)
	if err != nil {
		return nil, false, err
	}
	if current.Status == "REVOKED" {
		return current, false, nil
	}
	if current.Status != "GRANTED" {
		return nil, false, domain.ErrInvalidTransition
	}

	const query = `
		UPDATE secret_leases
		SET status = 'REVOKED', revoked_at = NOW(), record_version = record_version + 1
		WHERE lease_id = $1 AND status = 'GRANTED'
		  AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid)
		RETURNING ` + secretLeaseColumns + `;`

	var revoked *domain.SecretLease
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		revoked, scanErr = scanSecretLease(tx.QueryRow(ctx, query, leaseID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, domain.ErrInvalidTransition
		}
		s.log.Error("pg RevokeLease failed", zap.String("lease_id", leaseID), zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return revoked, true, nil
}

// RevokeLeasesBySecretPath mass-revokes every currently GRANTED lease for
// a secret_path, across every tenant — called by Rotate (context.md
// §7.2's fix: rotating a secret must invalidate leases pointing at the
// now-stale material, not just record that a rotation happened).
// Platform-scoped like FindSecretPolicyVersionByID above: rotating a
// secret invalidates it for every tenant that held a lease on it, not
// just one, and Rotate's handler already requires SECRET_ROTATE (a
// platform-scoped action). Returns every lease actually revoked so the
// caller can emit one audit entry per lease.
func (s *PgStore) RevokeLeasesBySecretPath(ctx context.Context, secretPath string) ([]*domain.SecretLease, error) {
	const query = `
		UPDATE secret_leases
		SET status = 'REVOKED', revoked_at = NOW(), record_version = record_version + 1
		WHERE secret_path = $1 AND status = 'GRANTED'
		RETURNING ` + secretLeaseColumns + `;`

	var revoked []*domain.SecretLease
	err := s.withPlatformScope(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, secretPath)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			l, scanErr := scanSecretLease(rows)
			if scanErr != nil {
				return scanErr
			}
			revoked = append(revoked, l)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg RevokeLeasesBySecretPath failed", zap.String("secret_path", secretPath), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return revoked, nil
}

// ── secret_access_audit_log ──────────────────────────────────────────────────

const auditLogColumns = `
	audit_log_id,
	event_type,
	secret_class,
	secret_path,
	requested_by_principal_id,
	acted_by_principal_id,
	tenant_id,
	legal_entity_id,
	lease_id,
	secret_policy_version_id,
	request_id,
	outcome_detail,
	correlation_id,
	recorded_at`

func scanAuditEntry(row pgx.Row) (*domain.SecretAccessAuditLog, error) {
	a := &domain.SecretAccessAuditLog{}
	err := row.Scan(
		&a.AuditLogID, &a.EventType, &a.SecretClass, &a.SecretPath,
		&a.RequestedByPrincipalID, &a.ActedByPrincipalID,
		&a.TenantID, &a.LegalEntityID,
		&a.LeaseID, &a.SecretPolicyVersionID, &a.RequestID,
		&a.OutcomeDetail, &a.CorrelationID, &a.RecordedAt,
	)
	return a, err
}

// RecordAuditEntry appends one immutable audit record. No conflict
// handling needed for REQUESTED/GRANTED/DENIED/REVOKED entries — every
// call is a new fact. Only ROTATED entries carry a request_id and are
// deduped, see RecordRotationAuditEntry... actually handled by the
// caller checking FindAuditEntryByRotationRequestID first (§below) since
// a plain INSERT here would violate the partial unique index on retry
// rather than gracefully no-op — callers rotating must check first.
func (s *PgStore) RecordAuditEntry(ctx context.Context, params domain.RecordAuditEntryParams) (*domain.SecretAccessAuditLog, error) {
	const query = `
		INSERT INTO secret_access_audit_log (
			event_type, secret_class, secret_path, requested_by_principal_id,
			acted_by_principal_id, tenant_id, legal_entity_id,
			secret_policy_version_id, lease_id,
			request_id, outcome_detail, correlation_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING ` + auditLogColumns + `;`

	var a *domain.SecretAccessAuditLog
	err := s.withRLS(ctx, derefOrEmpty(params.TenantID), func(tx pgx.Tx) error {
		var scanErr error
		a, scanErr = scanAuditEntry(tx.QueryRow(ctx, query,
			params.EventType, params.SecretClass, params.SecretPath, params.RequestedByPrincipalID,
			params.ActedByPrincipalID, params.TenantID, params.LegalEntityID,
			params.SecretPolicyVersionID, params.LeaseID,
			params.RequestID, params.OutcomeDetail, params.CorrelationID,
		))
		return scanErr
	})
	if err != nil {
		s.log.Error("pg RecordAuditEntry failed", zap.String("event_type", params.EventType), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

// FindAuditEntryByRotationRequestID looks up a prior ROTATED entry by its
// request_id — the dedup check Rotate must perform before calling the
// vault backend again, since a plain re-INSERT would just violate the
// partial unique index instead of returning the original outcome.
// Returns domain.ErrLeaseNotFound-shaped semantics via a plain nil,nil on
// no match (not found is a valid, expected outcome here, not an error).
//
// Runs under withPlatformScope, and must: ROTATED rows now carry the
// rotating caller's tenant_id (they used to be written with tenant_id =
// NULL, which made every rotation invisible in the audit query of the
// very tenants whose leases it revoked). A tenant-bound row is hidden by
// this table's FORCE-ROW-LEVEL-SECURITY policy from a connection with no
// app.tenant_id set — which is what this dedup lookup would be if it ran
// on the bare pool. It would then find nothing, report "no prior
// rotation", and let a retried request rotate the material a second
// time: the exact double-rotation the request_id dedup exists to
// prevent. Platform scope is the correct authority here rather than a
// tenant one, because the dedup question — "has THIS request_id already
// rotated anything, anywhere" — is platform-wide by definition, and
// SECRET_ROTATE is already authorized at platform scope before the
// handler reaches this call.
func (s *PgStore) FindAuditEntryByRotationRequestID(ctx context.Context, requestID string) (*domain.SecretAccessAuditLog, error) {
	const query = `
		SELECT ` + auditLogColumns + `
		FROM secret_access_audit_log
		WHERE event_type = 'ROTATED' AND request_id = $1;`

	var a *domain.SecretAccessAuditLog
	err := s.withPlatformScope(ctx, func(tx pgx.Tx) error {
		var scanErr error
		a, scanErr = scanAuditEntry(tx.QueryRow(ctx, query, requestID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		s.log.Error("pg FindAuditEntryByRotationRequestID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

// ListAuditLog returns a paginated, optionally-filtered slice of audit
// entries, newest first. Same pagination contract as ListLeases.
func (s *PgStore) ListAuditLog(ctx context.Context, filter AuditListFilter) ([]*domain.SecretAccessAuditLog, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	args := []any{}
	conditions := []string{}
	argIdx := 1
	addCond := func(cond string, val any) {
		conditions = append(conditions, fmt.Sprintf(cond, argIdx))
		args = append(args, val)
		argIdx++
	}

	if filter.TenantID != nil && *filter.TenantID != "" {
		addCond("tenant_id = $%d", *filter.TenantID)
	}
	if filter.RequestedByPrincipalID != "" {
		addCond("requested_by_principal_id = $%d", filter.RequestedByPrincipalID)
	}
	if filter.SecretPath != "" {
		addCond("secret_path = $%d", filter.SecretPath)
	}
	if filter.EventType != "" {
		addCond("event_type = $%d", filter.EventType)
	}
	if !filter.From.IsZero() {
		addCond("recorded_at >= $%d", filter.From)
	}
	if !filter.To.IsZero() {
		addCond("recorded_at <= $%d", filter.To)
	}

	where := ""
	if len(conditions) > 0 {
		where = "WHERE " + strings.Join(conditions, " AND ")
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM secret_access_audit_log
		%s
		ORDER BY recorded_at DESC
		LIMIT $%d OFFSET $%d`,
		auditLogColumns, where, argIdx, argIdx+1,
	)
	args = append(args, limit, filter.Offset)

	var results []*domain.SecretAccessAuditLog
	err := s.withRLS(ctx, derefOrEmpty(filter.TenantID), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			a, scanErr := scanAuditEntry(rows)
			if scanErr != nil {
				return scanErr
			}
			results = append(results, a)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListAuditLog failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return results, nil
}

// ── shared_secret_exceptions ─────────────────────────────────────────────────

const sharedSecretExceptionColumns = `
	exception_id,
	secret_path,
	reason,
	evidence_reference,
	approved_by_principal_id,
	tenant_id,
	expires_at,
	status,
	created_at,
	revoked_at,
	revoked_by_principal_id,
	record_version`

func scanSharedSecretException(row pgx.Row) (*domain.SharedSecretException, error) {
	e := &domain.SharedSecretException{}
	err := row.Scan(
		&e.ExceptionID, &e.SecretPath, &e.Reason, &e.EvidenceReference,
		&e.ApprovedByPrincipalID, &e.TenantID, &e.ExpiresAt, &e.Status,
		&e.CreatedAt, &e.RevokedAt, &e.RevokedBy, &e.RecordVersion,
	)
	return e, err
}

// CreateSharedSecretException records one evidence-backed exception,
// idempotently. Dedup key is (secret_path, tenant_id) while ACTIVE — the
// partial unique index from migration 000006. Returns created=false when a
// matching ACTIVE exception already exists, so the caller can replay the
// existing one verbatim instead of stacking a duplicate override.
func (s *PgStore) CreateSharedSecretException(ctx context.Context, params domain.SharedSecretException) (*domain.SharedSecretException, bool, error) {
	const query = `
		INSERT INTO shared_secret_exceptions (
			exception_id, secret_path, reason, evidence_reference,
			approved_by_principal_id, tenant_id, expires_at, status
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 'ACTIVE')
		ON CONFLICT DO NOTHING
		RETURNING ` + sharedSecretExceptionColumns + `;`

	const lookupQuery = `
		SELECT ` + sharedSecretExceptionColumns + `
		FROM shared_secret_exceptions
		WHERE secret_path = $1
		  AND COALESCE(tenant_id, '` + nilScopeUUID + `'::UUID) = COALESCE($2::uuid, '` + nilScopeUUID + `'::UUID)
		  AND status = 'ACTIVE';`

	var result *domain.SharedSecretException
	var created bool
	err := s.withRLS(ctx, derefOrEmpty(params.TenantID), func(tx pgx.Tx) error {
		e, err := scanSharedSecretException(tx.QueryRow(ctx, query,
			params.ExceptionID, params.SecretPath, params.Reason, params.EvidenceReference,
			params.ApprovedByPrincipalID, params.TenantID, params.ExpiresAt,
		))
		if err == nil {
			result, created = e, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		existing, err := scanSharedSecretException(tx.QueryRow(ctx, lookupQuery, params.SecretPath, params.TenantID))
		if err != nil {
			return err
		}
		if existing.Reason != params.Reason || existing.EvidenceReference != params.EvidenceReference || existing.ExpiresAt != params.ExpiresAt {
			s.log.Warn("shared secret exception dedup match but payload mismatch (409 conflict)",
				zap.String("exception_id", existing.ExceptionID),
			)
			return domain.ErrConflict
		}
		result, created = existing, false
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return nil, false, domain.ErrConflict
		}
		s.log.Error("pg CreateSharedSecretException failed", zap.String("secret_path", params.SecretPath), zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return result, created, nil
}

// FindSharedSecretExceptionByID looks up one exception visible to the
// caller's tenant, across statuses. tenantID "" means global-only visibility.
func (s *PgStore) FindSharedSecretExceptionByID(ctx context.Context, exceptionID, tenantID string) (*domain.SharedSecretException, error) {
	const query = `
		SELECT ` + sharedSecretExceptionColumns + `
		FROM shared_secret_exceptions
		WHERE exception_id = $1
		  AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid);`

	var result *domain.SharedSecretException
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		result, scanErr = scanSharedSecretException(tx.QueryRow(ctx, query, exceptionID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrSharedSecretExceptionNotFound
		}
		s.log.Error("pg FindSharedSecretExceptionByID failed", zap.String("exception_id", exceptionID), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return result, nil
}

// ListSharedSecretExceptions returns an optionally-status/secret_path
// filtered slice of register rows, newest first.
func (s *PgStore) ListSharedSecretExceptions(ctx context.Context, filter domain.ListSharedSecretExceptionsFilter) ([]*domain.SharedSecretException, error) {
	// Parenthesised: joined with AND below, the bare OR bound as
	// "tenant_id IS NULL OR (tenant_id = $1 AND status = .. AND secret_path = ..)",
	// so every GLOBAL exception came back whatever its status or path — and
	// emergency retrieval accepted a revoked global exception for another
	// secret as authority for this one.
	conditions := []string{"(tenant_id IS NULL OR tenant_id = NULLIF($1, '')::uuid)"}
	args := []any{filter.TenantID}
	argIdx := 2
	if filter.Status != "" {
		conditions = append(conditions, fmt.Sprintf("status = $%d", argIdx))
		args = append(args, filter.Status)
		argIdx++
	}
	if filter.SecretPath != "" {
		conditions = append(conditions, fmt.Sprintf("secret_path = $%d", argIdx))
		args = append(args, filter.SecretPath)
	}

	query := fmt.Sprintf(`
		SELECT %s
		FROM shared_secret_exceptions
		WHERE %s
		ORDER BY created_at DESC;`,
		sharedSecretExceptionColumns, strings.Join(conditions, " AND "),
	)

	var results []*domain.SharedSecretException
	err := s.withRLS(ctx, derefOrEmpty(filter.TenantID), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			e, scanErr := scanSharedSecretException(rows)
			if scanErr != nil {
				return scanErr
			}
			results = append(results, e)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListSharedSecretExceptions failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return results, nil
}

// RevokeSharedSecretException transitions ACTIVE -> REVOKED, recording the
// acting operator. Idempotent: already-REVOKED rows return created=false
// (no error); any other status (EXPIRED) is an invalid transition.
func (s *PgStore) RevokeSharedSecretException(ctx context.Context, exceptionID, tenantID, actorID string) (*domain.SharedSecretException, bool, error) {
	// Only an ACTIVE row transitions. The UPDATE used to match REVOKED rows as
	// well, so a repeat rewrote revoked_at, revoked_by and record_version (who
	// closed the window, and when, overwritten by whoever repeated the call),
	// and the changed flag was read off the row AFTER the update, so a real
	// transition reported changed=false (found live 3 Dec 2026).
	const update = `
		UPDATE shared_secret_exceptions
		SET status = 'REVOKED', revoked_at = NOW(), revoked_by_principal_id = $3, record_version = record_version + 1
		WHERE exception_id = $1
		  AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid)
		  AND status = 'ACTIVE'
		RETURNING ` + sharedSecretExceptionColumns + `;`
	const current = `
		SELECT ` + sharedSecretExceptionColumns + `
		FROM shared_secret_exceptions
		WHERE exception_id = $1
		  AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid);`

	var result *domain.SharedSecretException
	var changed bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		e, err := scanSharedSecretException(tx.QueryRow(ctx, update, exceptionID, tenantID, actorID))
		if err == nil {
			result, changed = e, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		e, err = scanSharedSecretException(tx.QueryRow(ctx, current, exceptionID, tenantID))
		if err != nil {
			return err
		}
		if e.Status != "REVOKED" {
			return domain.ErrInvalidTransition
		}
		result = e
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, domain.ErrInvalidTransition) {
			return nil, false, domain.ErrInvalidTransition
		}
		s.log.Error("pg RevokeSharedSecretException failed", zap.String("exception_id", exceptionID), zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return result, changed, nil
}

// ── secret_rotation_schedules ────────────────────────────────────────────────

// UpsertRotationSchedule creates (or resets) the rotation schedule for one
// secret policy version.
func (s *PgStore) UpsertRotationSchedule(ctx context.Context, secretPolicyVersionID string, intervalSeconds int, nextRotationAt time.Time) error {
	const query = `
		INSERT INTO secret_rotation_schedules
			(secret_policy_version_id, interval_seconds, next_rotation_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (secret_policy_version_id)
		DO UPDATE SET interval_seconds = EXCLUDED.interval_seconds,
		              next_rotation_at = EXCLUDED.next_rotation_at,
		              updated_at = NOW();`
	if _, err := s.pool.Exec(ctx, query, secretPolicyVersionID, intervalSeconds, nextRotationAt); err != nil {
		s.log.Error("pg UpsertRotationSchedule failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// ListDueRotations returns every scheduled version whose next_rotation_at
// has passed, joined back to its policy's path and class. Platform-scoped:
// the sweeper's rotation must be visible across tenants (same authority as
// Rotate), and the schedule table carries no tenant scope of its own.
func (s *PgStore) ListDueRotations(ctx context.Context, now time.Time) ([]*domain.DueRotation, error) {
	const query = `
		SELECT v.secret_policy_id, s.secret_policy_version_id, sp.secret_path, sp.secret_class, v.tenant_id, s.interval_seconds, s.next_rotation_at
		FROM secret_rotation_schedules s
		JOIN secret_policy_versions v ON v.secret_policy_version_id = s.secret_policy_version_id
		JOIN secret_policies sp ON sp.secret_policy_id = v.secret_policy_id
		WHERE s.next_rotation_at <= $1
		ORDER BY s.next_rotation_at;`

	var results []*domain.DueRotation
	err := s.withPlatformScope(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, now)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			d := &domain.DueRotation{}
			if err := rows.Scan(&d.SecretPolicyID, &d.SecretPolicyVersionID, &d.SecretPath, &d.SecretClass, &d.TenantID, &d.IntervalSeconds, &d.NextRotationAt); err != nil {
				return err
			}
			results = append(results, d)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListDueRotations failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return results, nil
}

// ClaimDueRotation atomically takes one due rotation for this caller: it
// moves next_rotation_at from the value the caller listed to claimUntil, and
// reports whether it did. A second sweeper (another replica, or the same one
// re-listing) sees a changed next_rotation_at and gets false, so a due secret
// is rotated once, not once per replica. A claim whose rotation then fails is
// simply due again at claimUntil.
func (s *PgStore) ClaimDueRotation(ctx context.Context, secretPolicyVersionID string, listedNext, claimUntil time.Time) (bool, error) {
	const query = `
		UPDATE secret_rotation_schedules
		SET next_rotation_at = $3, updated_at = NOW()
		WHERE secret_policy_version_id = $1 AND next_rotation_at = $2;`
	tag, err := s.pool.Exec(ctx, query, secretPolicyVersionID, listedNext, claimUntil)
	if err != nil {
		s.log.Error("pg ClaimDueRotation failed", zap.Error(err))
		return false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return tag.RowsAffected() == 1, nil
}

// UpdateRotationSchedule pushes a version's next_rotation_at forward after
// the sweeper (or a manual rotate) has completed a rotation.
func (s *PgStore) UpdateRotationSchedule(ctx context.Context, secretPolicyVersionID string, nextRotationAt time.Time) error {
	const query = `
		UPDATE secret_rotation_schedules
		SET next_rotation_at = $2, updated_at = NOW()
		WHERE secret_policy_version_id = $1;`
	tag, err := s.pool.Exec(ctx, query, secretPolicyVersionID, nextRotationAt)
	if err != nil {
		s.log.Error("pg UpdateRotationSchedule failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrRotationScheduleNotFound
	}
	return nil
}

// ─── compile-time interface check ──────────────────────────────────────────

var _ Store = (*PgStore)(nil)
