// Package store provides the PostgreSQL implementation of the authorization
// read and write model, including the core evaluation queries (RBAC grant
// lookup, delegation resolution, SoD conflict check).
//
// This package is the ONLY layer that touches the database directly.
// No SQL appears in handlers or domain packages.
package store

import (
	"context"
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

	"zoiko.io/identity-envelope/decisionledger"

	"zoiko.io/authorization-svc/internal/domain"
	"zoiko.io/authorization-svc/internal/retention"
)

// Store is the full read/write surface PgStore implements.
//
// Documentation, not a dependency: the handler declares its own narrower
// handler.AuthorizationStore and nothing references this one. It is kept
// because it is the one place the whole surface is listed with its contracts
// — but a method added to PgStore and not to this list makes the list a lie,
// which is the failure mode the comment it used to carry ("the interface
// consumed by the handler") already had.
type Store interface {
	CreateRole(ctx context.Context, params domain.CreateRoleParams) (*domain.Role, bool, error)
	FindRoleByID(ctx context.Context, roleID string) (*domain.Role, error)
	SetRoleActive(ctx context.Context, roleID, tenantID string, active bool) (*domain.Role, error)
	CreatePermissionBundle(ctx context.Context, params domain.CreatePermissionBundleParams) (*domain.PermissionBundle, error)

	CreateRoleAssignment(ctx context.Context, params domain.CreateRoleAssignmentParams) (*domain.PrincipalRoleAssignment, error)
	RevokeRoleAssignment(ctx context.Context, assignmentID, tenantID string) (*domain.PrincipalRoleAssignment, error)

	// ListRoleAssignments returns the assignments in tenantID scope, newest
	// first. principalID and roleID are optional filters — empty means "any".
	// activeOnly drops assignments that have already been revoked or have not
	// come into effect yet, which is what an operator deciding whether to
	// revoke needs to see; false returns the history too.
	//
	// Exists because there was no way to READ an assignment. Every write path
	// existed, so the console could create a grant and then never show it,
	// and revoking one required knowing an id that nothing surfaced.
	ListRoleAssignments(ctx context.Context, tenantID, principalID, roleID string, activeOnly bool) ([]domain.PrincipalRoleAssignment, error)

	CreateDelegatedAuthority(ctx context.Context, params domain.CreateDelegatedAuthorityParams) (*domain.DelegatedAuthority, error)
	FindDelegatedAuthorityByID(ctx context.Context, delegatedAuthorityID, tenantID string) (*domain.DelegatedAuthority, error)
	RevokeDelegatedAuthority(ctx context.Context, delegatedAuthorityID, tenantID string) (*domain.DelegatedAuthority, error)

	// ProjectDelegation and RevokeProjectedDelegation maintain the projection
	// of delegated-authority-svc's authority.* events — that service is the
	// authoritative owner of the concept (Doc 03 §9.3), and these are how this
	// table becomes the evaluation read-model rather than a rival write model.
	// Only internal/events.Consumer calls them; the admin API never does.
	ProjectDelegation(ctx context.Context, params domain.ProjectDelegationParams) (*domain.DelegatedAuthority, error)
	RevokeProjectedDelegation(ctx context.Context, sourceService, sourceDelegationID, tenantID string, version int64) (*domain.DelegatedAuthority, error)
	// FindDelegationCeilings returns the ceilings of the active delegations
	// that confer actionType on principalID in the entity right now.
	FindDelegationCeilings(ctx context.Context, principalID, legalEntityID, tenantID, actionType string) ([]domain.DelegationCeiling, error)

	CreateSoDRule(ctx context.Context, params domain.CreateSoDRuleParams) (*domain.SoDRule, error)

	// ListSoDRules returns the SoD rules that apply in tenantID scope: the
	// tenant's own rules plus the globally-applicable ones (tenant_id NULL),
	// which is exactly the set CheckSoDConflict evaluates against. Listing
	// only the tenant's own would show an operator a shorter rule set than
	// the one actually denying their requests.
	ListSoDRules(ctx context.Context, tenantID string) ([]domain.SoDRule, error)

	// FindGrantedActions returns the union of permitted_actions from every
	// currently-active role assignment + bundle for principalID in
	// legalEntityID, plus a human-readable basis string naming the
	// role(s) that granted them (empty slice + "" basis if none).
	//
	// tenantID scopes the role join. Empty means "no verified tenant" and
	// falls back to platform scope — see the implementation for why that
	// fallback still exists and what it costs.
	FindGrantedActions(ctx context.Context, principalID, legalEntityID, tenantID string) ([]string, string, error)
	FindGrantedActionsScoped(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID string) ([]string, string, error)

	// FindDelegatedActions returns the union of actions available to
	// principalID in legalEntityID via active, non-expired delegations —
	// i.e. actions the delegator(s) hold, that principalID may act on
	// their behalf for. tenantID scopes it exactly as above.
	FindDelegatedActions(ctx context.Context, principalID, legalEntityID, tenantID string) ([]string, string, error)
	FindDelegatedActionsScoped(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID string) ([]string, string, error)

	CreateAuthorityLimit(ctx context.Context, params domain.CreateAuthorityLimitParams) (*domain.AuthorityLimit, error)
	FindAuthorityLimitByID(ctx context.Context, limitID, tenantID string) (*domain.AuthorityLimit, error)
	ListAuthorityLimits(ctx context.Context, tenantID string, principalID, roleID, authorityType string) ([]domain.AuthorityLimit, error)

	// CheckSoDConflict returns the conflicting action name and true if
	// grantedActions already contains an action that conflicts with
	// candidateAction per an active sod_rules row. Only globally-applicable
	// rules (tenant_id IS NULL) are considered when tenantID is "" — pass
	// the caller's tenant to also bring that tenant's own SoD rules in.
	CheckSoDConflict(ctx context.Context, grantedActions []string, candidateAction, tenantID string) (string, bool, error)

	// CheckOwnObjectSoD reports whether a data-declared rule forbids the same
	// principal both owning and performing actionType — the dynamic SoD layer.
	CheckOwnObjectSoD(ctx context.Context, actionType, tenantID string) (bool, error)

	// The ABAC surface. CreateABACRule validates effect and operator against
	// what internal/abac can actually execute and refuses anything else, so a
	// condition nobody can evaluate cannot be stored — such a rule denies its
	// action for every principal holding it.
	CreateABACRule(ctx context.Context, params domain.CreateABACRuleParams) (*domain.ABACRule, error)
	SetABACRuleActive(ctx context.Context, abacRuleID, tenantID string, active bool) (*domain.ABACRule, error)
	ListABACRules(ctx context.Context, tenantID, actionType string) ([]domain.ABACRule, error)

	// FindABACRules returns the ACTIVE conditions guarding actionType in
	// tenantID scope — the tenant's own plus the platform-wide ones. This is
	// the evaluation read, and it returns an empty slice until somebody
	// declares a rule, which is what makes layer 5 a no-op by default.
	FindABACRules(ctx context.Context, actionType, tenantID string) ([]domain.ABACRule, error)

	RecordAccessDecision(ctx context.Context, params domain.RecordAccessDecisionParams) (*domain.AccessDecisionLog, error)

	// FindAccessDecisionByID returns the decision only if it was recorded in
	// tenantID scope. A decision recorded without a tenant is not readable
	// here at all - see RecordAccessDecisionParams.TenantID.
	FindAccessDecisionByID(ctx context.Context, accessDecisionID, tenantID string) (*domain.AccessDecisionLog, error)

	// ListAccessDecisions returns a keyset-paginated page of the decision log
	// in tenantID scope, newest first. This is what makes §8.3's "denials must
	// be evidentially retrievable" true — FindAccessDecisionByID alone is
	// retrieval only for a caller who already holds the id.
	//
	// tenantID is a separate argument from the filters on purpose, and a
	// tenantless call is REFUSED rather than served unscoped: unlike an
	// evaluation, nobody has to be able to read the whole platform's audit
	// trail.
	ListAccessDecisions(ctx context.Context, tenantID string, params domain.ListAccessDecisionsParams) (*domain.AccessDecisionPage, error)

	// ProjectPrincipalStatus upserts identity-context-svc's principal status.
	// Only internal/events.LifecycleConsumer calls it; there is deliberately
	// no admin route that writes this table — identity-context-svc is
	// authoritative for principal standing, and a console override would make
	// two services disagree about who is suspended.
	ProjectPrincipalStatus(ctx context.Context, params domain.ProjectPrincipalStatusParams) (*domain.PrincipalStatusProjection, error)

	// FindPrincipalStatus answers layer 0 of /v1/authorize. A principal with
	// no projected row is ACTIVE, so this returns
	// domain.PrincipalStatusActive rather than an error for the absent case —
	// the projection ships empty and the layer must be inert until a status
	// event arrives.
	FindPrincipalStatus(ctx context.Context, principalID, tenantID string) (string, error)

	// Privileged Access Management (JIT Elevation - ZS-IAM-001 §13 & §21).
	CreatePrivilegedSession(ctx context.Context, params domain.CreatePrivilegedSessionParams) (*domain.PrivilegedSession, error)
	FindPrivilegedSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.PrivilegedSession, error)
	ListPrivilegedSessions(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.PrivilegedSession, error)
	RevokePrivilegedSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.PrivilegedSession, error)

	// Break-Glass Emergency Sessions (ZS-IAM-001 §14 & §21).
	CreateBreakGlassSession(ctx context.Context, params domain.CreateBreakGlassSessionParams) (*domain.BreakGlassSession, error)
	FindBreakGlassSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.BreakGlassSession, error)
	ListBreakGlassSessions(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.BreakGlassSession, error)
	RevokeBreakGlassSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.BreakGlassSession, error)

	// Tenant Support Sessions (ZS-IAM-001 §15 & §21).
	CreateSupportSession(ctx context.Context, params domain.CreateSupportSessionParams) (*domain.SupportSession, error)
	FindSupportSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.SupportSession, error)
	ListSupportSessions(ctx context.Context, tenantID string, activeOnly bool) ([]domain.SupportSession, error)
	RevokeSupportSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.SupportSession, error)

	// Phase 5: Workload Identity & Access Reviews (ZS-IAM-001 §16, §21, §24).
	FindWorkloadBinding(ctx context.Context, workloadID, tenantID string) (*domain.WorkloadBinding, error)
	CreateWorkloadBinding(ctx context.Context, wb domain.WorkloadBinding) (*domain.WorkloadBinding, error)
}

// PgStore implements Store against a PostgreSQL cluster via pgxpool.
type PgStore struct {
	pool *pgxpool.Pool
	log  *zap.Logger
	// ledger, when set, builds the governance-ledger record of a decision
	// (nil = nothing to relay); see SetDecisionLedger.
	ledger func(domain.AccessDecisionLog) (*decisionledger.Record, error)
	// denyCollapse, when > 0, merges identical DENYs of one bucket into one
	// ledger record (000051, SetDenyCollapseWindow).
	denyCollapse time.Duration
}

// SetDecisionLedger makes RecordAccessDecision write the governance-ledger
// record build returns into decision_log_outbox (000047), in the decision's
// own transaction, so the two commit together or not at all (DL-3). build
// answers nil for a decision that is not relayed (D-DL-1: PERMIT, STEP_UP).
func (s *PgStore) SetDecisionLedger(build func(domain.AccessDecisionLog) (*decisionledger.Record, error)) {
	s.ledger = build
}

// New returns an open PgStore. Caller must call pool.Close() when done.
func New(pool *pgxpool.Pool, log *zap.Logger) *PgStore {
	return &PgStore{pool: pool, log: log}
}

// withRLS runs fn inside a transaction with app.tenant_id set for the
// session, so roles/sod_rules' tenant_isolation_policy has a value to
// enforce against. Mirrors tenant-entity-registry-svc's PgStore.withRLS.
// An empty tenantID is valid — it means "no specific tenant" and only
// ever matches a sod_rules row whose own tenant_id is NULL (a globally-
// applicable rule), never a real tenant's row.
func (s *PgStore) withRLS(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback error discarded intentionally on commit path

	// One round trip: the tenant and the audit context (actor, correlation,
	// reason) the configuration-history trigger records (000025).
	actor, correlationID, reason := domain.AuditFrom(ctx)
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true), set_config('app.actor_id', $2, true), set_config('app.correlation_id', $3, true), set_config('app.reason', $4, true)", tenantID, actor, correlationID, reason); err != nil {
		return fmt.Errorf("set_config app.tenant_id: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// withPlatformScope runs fn inside a transaction flagged as platform
// scope, which the roles policy treats as visible regardless of
// tenant_id.
//
// Two callers, for different reasons:
//
// FindRoleByID, whose entire purpose is to discover which tenant an unknown
// role_id belongs to — the caller cannot know the tenant to scope the read by
// until after this read returns, so this read structurally cannot be
// tenant-scoped without being pointless (same reasoning as
// secret-vault-integration-svc's FindSecretPolicyVersionByID). Safety comes
// from the caller (handler.go) always comparing the returned role's TenantID
// against the verified caller's own scope and refusing on mismatch — this
// function's result is never trusted as pre-authorized.
//
// FindGrantedActions, but ONLY when its caller supplied no tenant at all. That
// is a compatibility fallback for callers still on the pre-header convention,
// not a property of the query — see its own comment for what the unconditional
// form leaked. Anything else reaching for this should scope by tenant instead.
func (s *PgStore) withPlatformScope(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback error discarded intentionally on commit path

	actor, correlationID, reason := domain.AuditFrom(ctx)
	if _, err := tx.Exec(ctx, "SELECT set_config('app.platform_scope', 'true', true), set_config('app.actor_id', $1, true), set_config('app.correlation_id', $2, true), set_config('app.reason', $3, true)",
		actor, correlationID, reason); err != nil {
		return fmt.Errorf("set_config app.platform_scope: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ── roles ────────────────────────────────────────────────────────────────────

const roleColumns = `role_id, tenant_id, role_code, role_name, role_scope_type, active_flag, created_at, created_by_principal_id, version`

func scanRole(row pgx.Row) (*domain.Role, error) {
	r := &domain.Role{}
	err := row.Scan(&r.RoleID, &r.TenantID, &r.RoleCode, &r.RoleName, &r.RoleScopeType, &r.ActiveFlag, &r.CreatedAt, &r.CreatedByPrincipalID, &r.Version)
	return r, err
}

// FindRoleByID looks up a role by its UUID primary key, regardless of
// tenant — see withPlatformScope's doc comment for why this specific
// read has to run unscoped, and why that's safe.
func (s *PgStore) FindRoleByID(ctx context.Context, roleID string) (*domain.Role, error) {
	const query = `SELECT ` + roleColumns + ` FROM roles WHERE role_id = $1;`
	var r *domain.Role
	err := s.withPlatformScope(ctx, func(tx pgx.Tx) error {
		var scanErr error
		r, scanErr = scanRole(tx.QueryRow(ctx, query, roleID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRoleNotFound
		}
		s.log.Error("pg FindRoleByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// ListRoles returns the tenant's role catalogue, retired roles last.
//
// WHY THIS EXISTS. This service could create a role, retire it, reactivate it
// and attach permission bundles to it, and never once list what it held. Every
// admin write returned the row it had just written, so the only way to learn a
// role's id was to have been the caller that created it — and role_code, the
// idempotent creation key, could not be checked for collision before writing.
// A catalogue nobody can read is a catalogue nobody can audit: "which roles
// exist in this tenant, and which of them still grant anything" had no answer
// on this API at all.
//
// Retired roles are returned rather than filtered out by default, ordered
// last. A retired role grants nothing, but it is the reason a principal who
// used to hold access no longer does, and hiding it would make that
// unexplainable from the console. `activeOnly` narrows it for callers that
// genuinely only want what is in force.
//
// Tenant-scoped both ways — the explicit predicate and withRLS — for the
// reason SetRoleActive's comment sets out at length: on a NOBYPASSRLS role a
// missing app.tenant_id makes the FORCE policy predicate NULL and the
// statement match nothing, and on an owner connection the same statement
// reads every tenant's roles.
func (s *PgStore) ListRoles(ctx context.Context, tenantID string, activeOnly bool) ([]domain.Role, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	const query = `
		SELECT ` + roleColumns + `
		  FROM roles
		 WHERE tenant_id = $1::uuid
		   AND (NOT $2::boolean OR active_flag)
		 ORDER BY active_flag DESC, role_code
		 LIMIT 500;`

	var out []domain.Role
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, tenantID, activeOnly)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			r, scanErr := scanRole(rows)
			if scanErr != nil {
				return scanErr
			}
			out = append(out, *r)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListRoles failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// SetRoleActive flips a role's active_flag and returns the role as it now
// stands. This is the ONLY way to stop a role being enforced.
//
// WHY THIS EXISTS. active_flag has been on the roles table since the initial
// schema, and FindGrantedActions has always joined through it
// (`JOIN roles r ON ... AND r.active_flag`), so a false flag genuinely removes
// every action the role granted. What was missing was any route that could set
// it: this service could create a role and revoke an ASSIGNMENT, but never
// retire the role itself. access-control-svc, the governed authoring layer in
// front of this admin API, could therefore mark a role RETIRED in its own
// catalogue while every principal holding it kept the access — a retirement
// that was a label and not a control.
//
// Idempotent: retiring an already-retired role returns it unchanged with no
// error, because the caller's intent (this role must not grant anything) is
// already satisfied and a 409 would make a safe retry look like a failure.
// A missing role is still ErrRoleNotFound — that is a different fact.
//
// Deliberately does not touch principal_role_assignments. The assignments
// remain, and reactivating restores exactly the access that was suspended;
// cascading revocation would be irreversible and is a separate decision from
// "stop enforcing this role for now".
//
// TENANT SCOPE. tenantID is the caller's VERIFIED scope, and both controls
// that isolate it are applied: the explicit tenant_id predicate, and withRLS
// so the tenant_isolation_policy on `roles` has a value to enforce against.
// This UPDATE previously ran on s.pool with neither. Against a NOBYPASSRLS
// role - which is what zoiko_app is - app.tenant_id was never set, the FORCE
// policy predicate evaluated to NULL, and the statement matched zero rows, so
// every retire/reactivate answered 404 and role retirement did not work at
// all. Against an owner or superuser connection the same statement retired
// ANY tenant's role by id. One missing scope, two opposite failures.
func (s *PgStore) SetRoleActive(ctx context.Context, roleID, tenantID string, active bool, expectedVersion int64) (*domain.Role, error) {
	const query = `
		UPDATE roles SET active_flag = $3
		WHERE role_id = $1 AND tenant_id = $2::uuid
		  AND ($4::bigint = 0 OR version = $4)
		RETURNING ` + roleColumns + `;`

	var r *domain.Role
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		r, scanErr = scanRole(tx.QueryRow(ctx, query, roleID, tenantID, active, expectedVersion))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, s.conflictOr(ctx, tenantID, expectedVersion,
				`SELECT 1 FROM roles WHERE role_id = $1 AND tenant_id = $2::uuid`, roleID, domain.ErrRoleNotFound)
		}
		s.log.Error("pg SetRoleActive failed", zap.Error(err), zap.String("role_id", roleID), zap.Bool("active", active))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

func (s *PgStore) CreateRole(ctx context.Context, params domain.CreateRoleParams) (*domain.Role, bool, error) {
	if params.RoleID == "" {
		params.RoleID = uuid.New().String()
	}

	const query = `
		INSERT INTO roles (role_id, tenant_id, role_code, role_name, role_scope_type, created_by_principal_id)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, role_code) DO NOTHING
		RETURNING ` + roleColumns + `;`
	const lookupQuery = `SELECT ` + roleColumns + ` FROM roles WHERE tenant_id = $1 AND role_code = $2;`

	var result *domain.Role
	var created bool
	err := s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		r, err := scanRole(tx.QueryRow(ctx, query, params.RoleID, params.TenantID, params.RoleCode, params.RoleName, params.RoleScopeType, params.CreatedByPrincipalID))
		if err == nil {
			result, created = r, true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		existing, err := scanRole(tx.QueryRow(ctx, lookupQuery, params.TenantID, params.RoleCode))
		if err != nil {
			return err
		}
		if existing.RoleName != params.RoleName || existing.RoleScopeType != params.RoleScopeType {
			return domain.ErrConflict
		}
		result, created = existing, false
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return nil, false, domain.ErrConflict
		}
		s.log.Error("pg CreateRole failed", zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return result, created, nil
}

// ── permission_bundles ───────────────────────────────────────────────────────

const bundleColumns = `permission_bundle_id, role_id, bundle_code, permitted_actions, active_flag, created_at, version`

func scanBundle(row pgx.Row, extra ...any) (*domain.PermissionBundle, error) {
	b := &domain.PermissionBundle{}
	var rawActions []byte
	dest := []any{&b.PermissionBundleID, &b.RoleID, &b.BundleCode, &rawActions, &b.ActiveFlag, &b.CreatedAt, &b.Version}
	dest = append(dest, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(rawActions, &b.PermittedActions)
	return b, nil
}

// CreatePermissionBundle writes a bundle of permitted actions onto a role, and
// reports whether the row was CREATED or an existing bundle_code was REPLACED.
//
// WHY THE SECOND RETURN VALUE. The statement is an upsert on
// (role_id, bundle_code) — reposting a code overwrites permitted_actions
// wholesale. That is the right behaviour (a bundle is a declaration of what a
// role grants, and re-declaring it should converge), but it is destructive and
// it used to be invisible: the store returned the row with no indication of
// which path produced it, so a caller that had just silently emptied a role's
// grant set got the same 201 as one that created a bundle. Combined with there
// having been no way to LIST bundles, an operator could not discover the code
// was taken beforehand or that it had been replaced afterwards.
//
// `(xmax = 0)` is the standard discriminator: on the INSERT path xmax is zero,
// on the DO UPDATE path it carries the locking transaction. Verified against
// PostgreSQL 16 rather than assumed.
//
// Deliberately NOT changed to ON CONFLICT DO NOTHING or to a 409. Callers
// re-provision bundles from a declarative catalogue (access-control-svc is the
// governed authoring layer in front of this API), so refusing a repeat would
// break replay; what was missing was the caller being told which happened.
func (s *PgStore) CreatePermissionBundle(ctx context.Context, params domain.CreatePermissionBundleParams) (*domain.PermissionBundle, bool, error) {
	// The role is fetched for existence, and its tenant is what scopes the
	// INSERT below. permission_bundles carries no tenant_id of its own, so
	// the owning tenant is only knowable through this FK — which is also
	// exactly how 000007's policy reads it.
	role, err := s.FindRoleByID(ctx, params.RoleID)
	if err != nil {
		return nil, false, err
	}
	if params.PermissionBundleID == "" {
		params.PermissionBundleID = uuid.New().String()
	}
	actionsJSON, marshalErr := json.Marshal(params.PermittedActions)
	if marshalErr != nil {
		return nil, false, fmt.Errorf("marshal permitted_actions: %w", marshalErr)
	}

	const query = `
		INSERT INTO permission_bundles (permission_bundle_id, role_id, bundle_code, permitted_actions)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (role_id, bundle_code) DO UPDATE SET permitted_actions = EXCLUDED.permitted_actions
		 WHERE ($5::bigint = 0 OR permission_bundles.version = $5)
		RETURNING ` + bundleColumns + `, (xmax = 0) AS inserted;`

	// withRLS, not s.pool directly. This query went straight to the pool
	// until 000007 gave permission_bundles a policy, at which point every
	// INSERT began failing with SQLSTATE 42501 — app.tenant_id was never
	// set, so the policy's WITH CHECK could not match and refused the row.
	// The same shape obligations-svc had (nine pool-direct queries) and the
	// reason it only joined create-app-roles.sh after being fixed.
	var b *domain.PermissionBundle
	var created bool
	err = s.withRLS(ctx, role.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, params.PermissionBundleID, params.RoleID, params.BundleCode, actionsJSON, params.ExpectedVersion)
		scanned, scanErr := scanBundle(row, &created)
		if scanErr != nil {
			return scanErr
		}
		b = scanned
		return nil
	})
	// No row back from the upsert means the DO UPDATE's version guard
	// refused: the bundle exists at another version than the caller read.
	if errors.Is(err, pgx.ErrNoRows) && params.ExpectedVersion != 0 {
		return nil, false, domain.ErrVersionConflict
	}
	if err != nil {
		s.log.Error("pg CreatePermissionBundle failed", zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return b, created, nil
}

// ListPermissionBundles reads the bundles attached to one role — which is to
// say, what that role actually permits.
//
// WHY THIS EXISTS. permitted_actions was write-only. A role could be created,
// given bundles, retired and reactivated, and nothing could read back what it
// granted: ListRoles returns role_code / role_name / role_scope_type /
// active_flag and no actions at all, and the only other reader of this table
// is FindGrantedActions, which answers "what may THIS principal do" for one
// principal and one legal entity. So the console listed role LABELS. A
// role_code is a name an operator chose; the bundle is the control.
//
// It also made the upsert in CreatePermissionBundle unsafe to use: a
// bundle_code could not be checked for collision before writing, and a
// collision silently replaced the action set.
//
// TENANT SCOPE. Through the role FK in the predicate AND withRLS, matching
// 000007's policy exactly — this table has no tenant_id to filter on directly.
// The role's own tenant is checked here rather than trusted from the caller,
// so naming another tenant's role_id returns empty rather than its bundles.
//
// Retired bundles are included and ordered last. A retired bundle is why
// access someone used to have is gone; omitting it makes that unexplainable —
// the same reason ListRoles keeps retired roles.
func (s *PgStore) ListPermissionBundles(ctx context.Context, roleID, tenantID string) ([]domain.PermissionBundle, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	const query = `
		SELECT ` + bundleColumns + `
		  FROM permission_bundles pb
		 WHERE pb.role_id = $1::uuid
		   AND EXISTS (
		         SELECT 1 FROM roles r
		          WHERE r.role_id = pb.role_id
		            AND r.tenant_id = $2::uuid)
		 ORDER BY pb.active_flag DESC, pb.bundle_code
		 LIMIT 500;`

	var out []domain.PermissionBundle
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, roleID, tenantID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			b, scanErr := scanBundle(rows)
			if scanErr != nil {
				return scanErr
			}
			out = append(out, *b)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListPermissionBundles failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// SetPermissionBundleActive flips a bundle's active_flag — the only way to
// withdraw one bundle's actions from a role without retiring the whole role.
//
// WHY THIS EXISTS. active_flag has been on permission_bundles since the
// initial schema and BOTH evaluation reads join through it —
// FindGrantedActions (`JOIN permission_bundles pb ON ... AND pb.active_flag`)
// and FindDelegatedActions — so a false flag genuinely removes every action
// the bundle granted, from the next decision. No route, store method or
// console control could set it. This is the same defect SetSoDRuleActive was
// added to fix, on the granting side rather than the denying side: an off
// switch wired into the hot path with nothing able to reach it.
//
// What the workarounds cost, which is why the whole-role retire is not a
// substitute: retiring the ROLE withdraws every bundle it holds at once and
// suspends the role for every principal assigned it. Re-POSTing the bundle
// with a shorter action list is the other option, and it destroys the record
// of what was withdrawn. Neither can take back one bundle and leave the rest.
//
// Idempotent: retiring an already-retired bundle returns it unchanged with no
// error, because the caller's intent (these actions must not be granted) is
// already satisfied and a 409 would make a safe retry look like a failure.
// A bundle outside the caller's tenant is ErrPermissionBundleNotFound — a
// different fact, and 404-not-403 so a probe cannot confirm the id exists.
//
// No delete. The bundle stays readable because a grant recorded in the
// decision log as `rbac:role=<code>` is only explainable while the actions
// that role held can still be looked up.
func (s *PgStore) SetPermissionBundleActive(ctx context.Context, permissionBundleID, tenantID string, active bool, expectedVersion int64) (*domain.PermissionBundle, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	const query = `
		UPDATE permission_bundles pb
		   SET active_flag = $3
		 WHERE pb.permission_bundle_id = $1::uuid
		   AND ($4::bigint = 0 OR pb.version = $4)
		   AND EXISTS (
		         SELECT 1 FROM roles r
		          WHERE r.role_id = pb.role_id
		            AND r.tenant_id = $2::uuid)
		RETURNING ` + bundleColumns + `;`

	var b *domain.PermissionBundle
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		scanned, scanErr := scanBundle(tx.QueryRow(ctx, query, permissionBundleID, tenantID, active, expectedVersion))
		if scanErr != nil {
			return scanErr
		}
		b = scanned
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, s.conflictOr(ctx, tenantID, expectedVersion,
				`SELECT 1 FROM permission_bundles pb WHERE pb.permission_bundle_id = $1::uuid
				    AND EXISTS (SELECT 1 FROM roles r WHERE r.role_id = pb.role_id AND r.tenant_id = $2::uuid)`,
				permissionBundleID, domain.ErrPermissionBundleNotFound)
		}
		s.log.Error("pg SetPermissionBundleActive failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return b, nil
}

// FindPermissionBundleByID reads one bundle, scoped to tenantID through its
// role. A bundle in another tenant reports ErrPermissionBundleNotFound, same as
// a missing one.
func (s *PgStore) FindPermissionBundleByID(ctx context.Context, permissionBundleID, tenantID string) (*domain.PermissionBundle, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	const query = `
		SELECT ` + bundleColumns + `
		  FROM permission_bundles pb
		 WHERE pb.permission_bundle_id = $1::uuid
		   AND EXISTS (
		         SELECT 1 FROM roles r
		          WHERE r.role_id = pb.role_id
		            AND r.tenant_id = $2::uuid);`

	var b *domain.PermissionBundle
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		scanned, scanErr := scanBundle(tx.QueryRow(ctx, query, permissionBundleID, tenantID))
		if scanErr != nil {
			return scanErr
		}
		b = scanned
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrPermissionBundleNotFound
		}
		s.log.Error("pg FindPermissionBundleByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return b, nil
}

// conflictOr tells a stale expected_version apart from a missing row, after an
// UPDATE guarded by `version = expected` matched nothing. With no expected
// version the answer is notFound, as before. existsQuery takes ($1 id,
// $2 tenant) and must apply the same tenant scope the UPDATE did, so a row in
// another tenant still reads as not found.
func (s *PgStore) conflictOr(ctx context.Context, tenantID string, expectedVersion int64, existsQuery, id string, notFound error) error {
	if expectedVersion == 0 {
		return notFound
	}
	exists := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var one int
		scanErr := tx.QueryRow(ctx, existsQuery, id, tenantID).Scan(&one)
		if errors.Is(scanErr, pgx.ErrNoRows) {
			return nil
		}
		exists = scanErr == nil
		return scanErr
	})
	if err != nil {
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if exists {
		return domain.ErrVersionConflict
	}
	return notFound
}

// ── principal_role_assignments ───────────────────────────────────────────────

const assignmentColumns = `principal_role_assignment_id, principal_id, role_id, legal_entity_id, book_id, org_unit_id, effective_from, effective_to, assigned_by, created_at,
	approval_status, approved_by, approval_reference, approval_decided_at, approval_expires_at,
	suspended_at, suspended_by, suspension_reason, version`

func scanAssignment(row pgx.Row) (*domain.PrincipalRoleAssignment, error) {
	a := &domain.PrincipalRoleAssignment{}
	err := row.Scan(assignmentDest(a)...)
	return a, err
}

// assignmentDest is the scan destination list matching assignmentColumns.
func assignmentDest(a *domain.PrincipalRoleAssignment, extra ...any) []any {
	return append([]any{&a.PrincipalRoleAssignmentID, &a.PrincipalID, &a.RoleID, &a.LegalEntityID, &a.BookID, &a.OrgUnitID,
		&a.EffectiveFrom, &a.EffectiveTo, &a.AssignedBy, &a.CreatedAt,
		&a.ApprovalStatus, &a.ApprovedBy, &a.ApprovalReference, &a.ApprovalDecidedAt, &a.ApprovalExpiresAt,
		&a.SuspendedAt, &a.SuspendedBy, &a.SuspensionReason, &a.Version}, extra...)
}

func (s *PgStore) CreateRoleAssignment(ctx context.Context, params domain.CreateRoleAssignmentParams) (*domain.PrincipalRoleAssignment, error) {
	role, err := s.FindRoleByID(ctx, params.RoleID)
	if err != nil {
		return nil, err
	}
	// A nil LegalEntityID means "grant across the whole tenant" — only
	// coherent for a role whose own scope is TENANT. Granting an
	// entity-scoped role with no entity would silently make it apply
	// everywhere, defeating the point of role_scope_type.
	if params.LegalEntityID == nil && role.RoleScopeType != "TENANT" {
		return nil, domain.ErrLegalEntityRequiredForRoleScope
	}
	if params.PrincipalRoleAssignmentID == "" {
		params.PrincipalRoleAssignmentID = uuid.New().String()
	}

	const query = `
		INSERT INTO principal_role_assignments (principal_role_assignment_id, principal_id, role_id, legal_entity_id, book_id, org_unit_id, effective_from, assigned_by, effective_to,
			approval_status, approved_by, approval_reference, approval_expires_at, approval_decided_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, COALESCE(NULLIF($10, ''), 'APPROVED'), $11, $12, $13,
			CASE WHEN COALESCE(NULLIF($10, ''), 'APPROVED') = 'APPROVED' AND $11::text IS NOT NULL THEN NOW() END)
		RETURNING ` + assignmentColumns + `;`

	// Scoped to the role's tenant, for the reason CreatePermissionBundle
	// above is: principal_role_assignments has no tenant_id column, so
	// 000007's policy resolves the tenant through this same role FK, and the
	// INSERT needs app.tenant_id installed to satisfy its WITH CHECK.
	var a *domain.PrincipalRoleAssignment
	err = s.withRLS(ctx, role.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		a, scanErr = scanAssignment(tx.QueryRow(ctx, query,
			params.PrincipalRoleAssignmentID, params.PrincipalID, params.RoleID,
			params.LegalEntityID, params.BookID, params.OrgUnitID, params.EffectiveFrom, params.AssignedBy, params.EffectiveTo,
			params.ApprovalStatus, params.ApprovedBy, params.ApprovalReference, params.ApprovalExpiresAt))
		return scanErr
	})
	if err != nil {
		s.log.Error("pg CreateRoleAssignment failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

// RevokeRoleAssignment ends an assignment, scoped to tenantID through the
// assignment's role — principal_role_assignments has no tenant_id column
// of its own, only legal_entity_id, so the join through roles is how
// "does this assignment belong to the caller's tenant" is answered at
// all. A cross-tenant attempt reports ErrRoleAssignmentNotFound, same as
// a genuinely missing one — it must not confirm another tenant's
// assignment exists.
func (s *PgStore) RevokeRoleAssignment(ctx context.Context, assignmentID, tenantID string) (*domain.PrincipalRoleAssignment, error) {
	const query = `
		UPDATE principal_role_assignments
		SET effective_to = NOW()
		WHERE principal_role_assignment_id = $1
		  AND (effective_to IS NULL OR effective_to > NOW())
		  AND role_id IN (SELECT role_id FROM roles WHERE tenant_id = $2)
		RETURNING ` + assignmentColumns + `;`

	// The subquery reads `roles`, which carries RLS — without app.tenant_id
	// set, the subquery would see zero rows regardless of the WHERE
	// tenant_id = $2 predicate, since RLS filters before that clause ever
	// runs.
	var a *domain.PrincipalRoleAssignment
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		a, scanErr = scanAssignment(tx.QueryRow(ctx, query, assignmentID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRoleAssignmentNotFound
		}
		s.log.Error("pg RevokeRoleAssignment failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

// ScheduleRoleAssignmentEnd ends an assignment at a future instant
// (Authorization Standard §9 "Revocation: immediate or effective-dated
// removal"). It only ever brings an end EARLIER: an assignment already ending
// before at keeps its end, so scheduling can never extend access. Scoped to
// tenantID through the role, exactly as RevokeRoleAssignment is; an assignment
// that has already ended is ErrRoleAssignmentNotFound.
func (s *PgStore) ScheduleRoleAssignmentEnd(ctx context.Context, assignmentID, tenantID string, at time.Time) (*domain.PrincipalRoleAssignment, error) {
	const query = `
		UPDATE principal_role_assignments
		SET effective_to = LEAST(COALESCE(effective_to, 'infinity'::timestamptz), $3)
		WHERE principal_role_assignment_id = $1
		  AND (effective_to IS NULL OR effective_to > NOW())
		  AND role_id IN (SELECT role_id FROM roles WHERE tenant_id = $2)
		RETURNING ` + assignmentColumns + `;`

	var a *domain.PrincipalRoleAssignment
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		a, scanErr = scanAssignment(tx.QueryRow(ctx, query, assignmentID, tenantID, at))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRoleAssignmentNotFound
		}
		s.log.Error("pg ScheduleRoleAssignmentEnd failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

// DecideRoleAssignment records the checker's decision on a PENDING_APPROVAL
// assignment: APPROVED (it starts granting) or REJECTED. A decision after the
// window has passed records EXPIRED instead and returns ErrApprovalExpired —
// an approval that arrives late must not activate the grant (GOV-12
// "Expired"). One guarded UPDATE, so two checkers racing cannot both decide.
func (s *PgStore) DecideRoleAssignment(ctx context.Context, assignmentID, tenantID, decision, deciderPrincipalID string) (*domain.PrincipalRoleAssignment, error) {
	if decision != domain.ApprovalApproved && decision != domain.ApprovalRejected {
		return nil, fmt.Errorf("invalid approval decision %q", decision)
	}
	const query = `
		UPDATE principal_role_assignments
		   SET approval_status = CASE WHEN approval_expires_at IS NOT NULL AND approval_expires_at <= NOW() THEN 'EXPIRED' ELSE $3 END,
		       approved_by = CASE WHEN approval_expires_at IS NOT NULL AND approval_expires_at <= NOW() THEN NULL ELSE $4 END,
		       approval_decided_at = NOW()
		 WHERE principal_role_assignment_id = $1
		   AND approval_status = 'PENDING_APPROVAL'
		   AND role_id IN (SELECT role_id FROM roles WHERE tenant_id = $2)
		RETURNING ` + assignmentColumns + `;`
	var a *domain.PrincipalRoleAssignment
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		a, scanErr = scanAssignment(tx.QueryRow(ctx, query, assignmentID, tenantID, decision, deciderPrincipalID))
		return scanErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, findErr := s.FindRoleAssignmentByID(ctx, assignmentID, tenantID); findErr != nil {
			return nil, findErr
		}
		return nil, domain.ErrApprovalNotPending
	}
	if err != nil {
		s.log.Error("pg DecideRoleAssignment failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if a.ApprovalStatus == domain.ApprovalExpired {
		return a, domain.ErrApprovalExpired
	}
	return a, nil
}

// FindRoleAssignmentsAsOf reconstructs the assignments that granted in the
// tenant at asOf (ORG-06 GetAssignmentsAsOf), from the 000038 history: each
// assignment's latest state recorded at or before asOf, kept when that state
// was approved, not suspended, and effective at asOf. A state recorded after
// asOf — a later backdated grant, a later revocation — does not rewrite what
// was true then. principalID narrows it to one principal; "" is everyone.
func (s *PgStore) FindRoleAssignmentsAsOf(ctx context.Context, tenantID, principalID string, asOf time.Time) ([]domain.PrincipalRoleAssignment, error) {
	const query = `
		SELECT s.snapshot
		  FROM (SELECT DISTINCT ON (h.principal_role_assignment_id) h.snapshot
		          FROM principal_role_assignment_history h
		          JOIN roles r ON r.role_id = (h.snapshot->>'role_id')::uuid
		         WHERE r.tenant_id = $1::uuid
		           AND h.recorded_at <= $2
		           AND ($3 = '' OR h.snapshot->>'principal_id' = $3)
		         ORDER BY h.principal_role_assignment_id, h.recorded_at DESC, h.history_id DESC) s
		 WHERE s.snapshot->>'approval_status' = 'APPROVED'
		   AND s.snapshot->>'suspended_at' IS NULL
		   AND (s.snapshot->>'effective_from')::timestamptz <= $2
		   AND (s.snapshot->>'effective_to' IS NULL OR (s.snapshot->>'effective_to')::timestamptz > $2)
		 ORDER BY s.snapshot->>'principal_id', (s.snapshot->>'effective_from')::timestamptz, s.snapshot->>'principal_role_assignment_id'
		 LIMIT 5000;`

	out := []domain.PrincipalRoleAssignment{}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, tenantID, asOf, principalID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			if scanErr := rows.Scan(&raw); scanErr != nil {
				return scanErr
			}
			var a domain.PrincipalRoleAssignment
			if jErr := json.Unmarshal(raw, &a); jErr != nil {
				return fmt.Errorf("decode assignment snapshot: %w", jErr)
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg FindRoleAssignmentsAsOf failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// FindRoleAssignmentByID reads one assignment, scoped to tenantID through its
// role. One in another tenant reports ErrRoleAssignmentNotFound, same as a
// missing one.
func (s *PgStore) FindRoleAssignmentByID(ctx context.Context, assignmentID, tenantID string) (*domain.PrincipalRoleAssignment, error) {
	const query = `
		SELECT ` + assignmentColumns + `
		  FROM principal_role_assignments
		 WHERE principal_role_assignment_id = $1
		   AND role_id IN (SELECT role_id FROM roles WHERE tenant_id = $2);`

	var a *domain.PrincipalRoleAssignment
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		a, scanErr = scanAssignment(tx.QueryRow(ctx, query, assignmentID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRoleAssignmentNotFound
		}
		s.log.Error("pg FindRoleAssignmentByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return a, nil
}

// maxAssignmentPage caps one page of QueryRoleAssignments.
const maxAssignmentPage = 500

// QueryRoleAssignments is ListRoleAssignments with paging and, on request,
// usage. ListRoleAssignments stops at 500 rows with nothing to say so, which
// made an access review over a role with more holders than that silently
// review only some of them; an offset lets a caller read every page.
//
// IncludeUsage adds, per row, the last GRANTED decision whose basis names the
// row's role ("rbac:role=CODE[,CODE...]") for that principal, and the
// principal's projected status. Read for reviews (§24 dormancy and orphan
// detection), never for a decision.
func (s *PgStore) QueryRoleAssignments(ctx context.Context, q domain.AssignmentQuery) ([]domain.PrincipalRoleAssignment, error) {
	limit := q.Limit
	if limit <= 0 || limit > maxAssignmentPage {
		limit = maxAssignmentPage
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	usage := `NULL::timestamptz, ''`
	if q.IncludeUsage {
		usage = `
		       (SELECT max(d.decided_at) FROM access_decision_log d
		         WHERE d.principal_id = a.principal_id
		           AND d.decision_outcome = 'GRANTED'
		           AND (d.matched_grants @> jsonb_build_array('assignment:' || a.principal_role_assignment_id::text)
		                OR (NOT d.matched_grants::text LIKE '%"assignment:%'
		                    AND d.decision_basis LIKE 'rbac:role=%'
		                    AND r.role_code = ANY (string_to_array(substring(d.decision_basis FROM 'rbac:role=(.*)$'), ','))))),
		       COALESCE((SELECT ps.status FROM principal_status_projection ps
		                  WHERE ps.principal_id = a.principal_id AND ps.tenant_id::text = r.tenant_id::text), 'ACTIVE')`
	}
	query := `
		SELECT a.principal_role_assignment_id, a.principal_id, a.role_id, a.legal_entity_id, a.book_id, a.org_unit_id,
		       a.effective_from, a.effective_to, a.assigned_by, a.created_at,
		       a.approval_status, a.approved_by, a.approval_reference, a.approval_decided_at, a.approval_expires_at,
		       a.suspended_at, a.suspended_by, a.suspension_reason, a.version, ` + usage + `
		  FROM principal_role_assignments a
		  JOIN roles r ON r.role_id = a.role_id
		 WHERE r.tenant_id = $1
		   AND ($2 = '' OR a.principal_id = $2)
		   AND ($3 = '' OR a.role_id::text = $3)`
	if q.ActiveOnly {
		query += `
		   AND a.effective_from <= NOW()
		   AND (a.effective_to IS NULL OR a.effective_to > NOW())`
	}
	args := []any{q.TenantID, q.PrincipalID, q.RoleID, limit}
	if q.Keyset {
		// API-4: a total order on the primary key, resumed after the cursor.
		query += `
		   AND ($5 = '' OR a.principal_role_assignment_id::text > $5)
		 ORDER BY a.principal_role_assignment_id::text
		 LIMIT $4;`
		args = append(args, q.AfterID)
	} else {
		query += `
		 ORDER BY a.created_at DESC, a.principal_role_assignment_id
		 LIMIT $4 OFFSET $5;`
		args = append(args, offset)
	}

	var out []domain.PrincipalRoleAssignment
	err := s.withRLS(ctx, q.TenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, args...)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var a domain.PrincipalRoleAssignment
			var status string
			if scanErr := rows.Scan(assignmentDest(&a, &a.LastGrantedAt, &status)...); scanErr != nil {
				return scanErr
			}
			a.PrincipalStatus = status
			out = append(out, a)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg QueryRoleAssignments failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// ListRoleAssignments implements Store.
//
// Scoped the same way RevokeRoleAssignment is — through the role's tenant,
// since principal_role_assignments carries no tenant_id of its own. As of
// migration 000007 the table also has its own RLS policy reading the same
// FK, so this is now defended twice: drop the predicate below and the policy
// still returns nothing rather than everything.
func (s *PgStore) ListRoleAssignments(ctx context.Context, tenantID, principalID, roleID string, activeOnly bool) ([]domain.PrincipalRoleAssignment, error) {
	// $2/$3 are optional filters: the NULLIF-style '' check keeps this one
	// query rather than four, and pgx sends the empty string as a real
	// parameter so there is no SQL assembled from input anywhere here.
	query := `
		SELECT ` + assignmentColumns + `
		  FROM principal_role_assignments
		 WHERE role_id IN (SELECT role_id FROM roles WHERE tenant_id = $1)
		   AND ($2 = '' OR principal_id = $2)
		   AND ($3 = '' OR role_id::text = $3)`
	if activeOnly {
		query += `
		   AND effective_from <= NOW()
		   AND (effective_to IS NULL OR effective_to > NOW())`
	}
	query += `
		 ORDER BY created_at DESC
		 LIMIT 500;`

	var out []domain.PrincipalRoleAssignment
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, tenantID, principalID, roleID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			var a domain.PrincipalRoleAssignment
			if scanErr := rows.Scan(assignmentDest(&a)...); scanErr != nil {
				return scanErr
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListRoleAssignments failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// ── delegated_authorities ────────────────────────────────────────────────────

const delegationColumns = `delegated_authority_id, tenant_id, delegator_principal_id, delegate_principal_id, scope_type, legal_entity_id, book_id, org_unit_id, authority_limit_type, authority_limit_value, delegated_actions, source_service, source_delegation_id, effective_from, effective_to, revocation_status, created_at`

func scanDelegation(row pgx.Row) (*domain.DelegatedAuthority, error) {
	d := &domain.DelegatedAuthority{}
	// delegated_actions is JSONB and nullable, so it is scanned as raw bytes
	// rather than into []string directly: pgx maps SQL NULL to a nil slice
	// only for array types, and this column is jsonb — a nil destination
	// would be an error instead of "full authority".
	var rawActions []byte
	err := row.Scan(&d.DelegatedAuthorityID, &d.TenantID, &d.DelegatorPrincipalID, &d.DelegatePrincipalID, &d.ScopeType, &d.LegalEntityID,
		&d.BookID, &d.OrgUnitID,
		&d.AuthorityLimitType, &d.AuthorityLimitValue, &rawActions, &d.SourceService, &d.SourceDelegationID,
		&d.EffectiveFrom, &d.EffectiveTo, &d.RevocationStatus, &d.CreatedAt)
	if err == nil && len(rawActions) > 0 {
		_ = json.Unmarshal(rawActions, &d.DelegatedActions)
	}
	return d, err
}

// marshalActionSubset renders a delegated-actions subset for the JSONB column.
// A nil or empty slice becomes SQL NULL, which is "the delegator's full
// authority" — the same meaning every row written before 000008 carries.
//
// Empty is folded into NULL deliberately: a JSON `[]` would be a delegation
// that confers precisely nothing, which is not a thing anyone means to create,
// and it would be indistinguishable in the register from one that confers
// everything.
func marshalActionSubset(actions []string) any {
	if len(actions) == 0 {
		return nil
	}
	raw, err := json.Marshal(actions)
	if err != nil {
		return nil
	}
	return raw
}

func (s *PgStore) CreateDelegatedAuthority(ctx context.Context, params domain.CreateDelegatedAuthorityParams) (*domain.DelegatedAuthority, error) {
	if params.DelegatedAuthorityID == "" {
		params.DelegatedAuthorityID = uuid.New().String()
	}

	if params.TenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	const query = `
		INSERT INTO delegated_authorities (delegated_authority_id, tenant_id, delegator_principal_id, delegate_principal_id, scope_type, legal_entity_id, book_id, org_unit_id, authority_limit_type, authority_limit_value, delegated_actions, source_service, source_delegation_id, effective_from, effective_to,
			reason, approval_reference)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULLIF($12, ''), NULLIF($13, ''), $14, $15, $16, $17)
		RETURNING ` + delegationColumns + `;`

	var d *domain.DelegatedAuthority
	err := s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		d, scanErr = scanDelegation(tx.QueryRow(ctx, query, params.DelegatedAuthorityID, params.TenantID, params.DelegatorPrincipalID, params.DelegatePrincipalID,
			params.ScopeType, params.LegalEntityID, params.BookID, params.OrgUnitID, params.AuthorityLimitType, params.AuthorityLimitValue,
			marshalActionSubset(params.DelegatedActions), params.SourceService, params.SourceDelegationID,
			params.EffectiveFrom, params.EffectiveTo, params.Reason, params.ApprovalReference))
		return scanErr
	})
	if err != nil {
		s.log.Error("pg CreateDelegatedAuthority failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return d, nil
}

// ProjectDelegation upserts the delegation described by an upstream
// authority.delegated event, keyed on (source_service, source_delegation_id).
//
// UPSERT, not INSERT. Kafka redelivers, consumers restart, and an INSERT per
// delivery would turn one upstream delegation into several rows that
// FindDelegatedActions would then union — a duplicate grant, arrived at by
// retry. The unique partial index from 000008 is what ON CONFLICT targets.
//
// A projected row that arrives again with a LATER effective_to (upstream
// extended the delegation) is updated; the update also resets
// revocation_status to ACTIVE, because upstream re-emitting a delegated event
// for an id it had revoked means it has re-granted it, and upstream is the
// authority on that.
func (s *PgStore) ProjectDelegation(ctx context.Context, params domain.ProjectDelegationParams) (*domain.DelegatedAuthority, error) {
	if params.TenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if params.SourceService == "" || params.SourceDelegationID == "" {
		return nil, domain.ErrProjectionSourceRequired
	}

	// scope_type is ACTION_SUBSET whenever the event named actions, which it
	// always does — upstream delegates one action_type per grant. FULL is the
	// honest label only for a delegation that confers everything.
	scopeType := "FULL"
	if len(params.DelegatedActions) > 0 {
		scopeType = "ACTION_SUBSET"
	}

	const query = `
		INSERT INTO delegated_authorities (
			tenant_id, delegator_principal_id, delegate_principal_id, scope_type,
			legal_entity_id, book_id, org_unit_id, delegated_actions, source_service, source_delegation_id,
			effective_from, effective_to, source_version,
			delegation_limit_minor, delegation_limit_currency, delegation_limit_quantity)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT (source_service, source_delegation_id)
			WHERE source_delegation_id IS NOT NULL
		DO UPDATE SET
			delegator_principal_id = EXCLUDED.delegator_principal_id,
			delegate_principal_id  = EXCLUDED.delegate_principal_id,
			scope_type             = EXCLUDED.scope_type,
			legal_entity_id        = EXCLUDED.legal_entity_id,
			book_id                = EXCLUDED.book_id,
			org_unit_id            = EXCLUDED.org_unit_id,
			delegated_actions      = EXCLUDED.delegated_actions,
			effective_from         = EXCLUDED.effective_from,
			effective_to           = EXCLUDED.effective_to,
			source_version         = EXCLUDED.source_version,
			delegation_limit_minor    = EXCLUDED.delegation_limit_minor,
			delegation_limit_currency = EXCLUDED.delegation_limit_currency,
			delegation_limit_quantity = EXCLUDED.delegation_limit_quantity,
			revocation_status      = 'ACTIVE'
		-- A replayed older event must not undo a later suspension or
		-- revocation; version 0 is an event from before versions existed.
		WHERE delegated_authorities.source_version <= EXCLUDED.source_version
		RETURNING ` + delegationColumns + `;`

	var d *domain.DelegatedAuthority
	err := s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		d, scanErr = scanDelegation(tx.QueryRow(ctx, query,
			params.TenantID, params.DelegatorPrincipalID, params.DelegatePrincipalID, scopeType,
			params.LegalEntityID, params.BookID, params.OrgUnitID, marshalActionSubset(params.DelegatedActions),
			params.SourceService, params.SourceDelegationID,
			params.EffectiveFrom, params.EffectiveTo, params.SourceVersion,
			params.LimitMinor, params.LimitCurrency, params.LimitQuantity))
		return scanErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// The conflict's WHERE refused it: older than the stored projection.
		return nil, domain.ErrStaleProjection
	}
	if err != nil {
		s.log.Error("pg ProjectDelegation failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return d, nil
}

// FindGrantedActionsInTenant returns every action principalID currently holds
// through an active role anywhere in the tenant — the question a tenant-level
// segregation check asks ("does the approver hold a conflicting duty"), which
// is not scoped to one legal entity.
func (s *PgStore) FindGrantedActionsInTenant(ctx context.Context, principalID, tenantID string) ([]string, error) {
	const query = `
		SELECT DISTINCT a
		  FROM principal_role_assignments pra
		  JOIN roles r ON r.role_id = pra.role_id AND r.active_flag
		  JOIN permission_bundles pb ON pb.role_id = r.role_id AND pb.active_flag
		 CROSS JOIN LATERAL jsonb_array_elements_text(pb.permitted_actions) a
		 WHERE pra.principal_id = $1
		   AND r.tenant_id = $2::uuid
		   AND pra.effective_from <= NOW()
		   AND (pra.effective_to IS NULL OR pra.effective_to > NOW())
		 ORDER BY a`
	var out []string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, principalID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// FindDelegationCeilings returns the ceiling each currently effective
// delegation conferring actionType on principalID carries. Matching mirrors
// FindDelegatedActionsScoped: same entity rule, same window, and a delegation
// with no action subset confers every action.
func (s *PgStore) FindDelegationCeilings(ctx context.Context, principalID, legalEntityID, tenantID, actionType string) ([]domain.DelegationCeiling, error) {
	const query = `
		SELECT COALESCE(da.source_delegation_id, da.delegated_authority_id::text), da.delegator_principal_id,
		       da.delegation_limit_minor, da.delegation_limit_currency, da.delegation_limit_quantity
		  FROM delegated_authorities da
		 WHERE da.delegate_principal_id = $1
		   AND (da.legal_entity_id = $2 OR (da.legal_entity_id IS NULL AND $3 != ''))
		   AND ($3 = '' OR da.tenant_id::text = $3)
		   AND da.revocation_status = 'ACTIVE'
		   AND da.effective_from <= NOW()
		   AND (da.effective_to IS NULL OR da.effective_to > NOW())
		   AND (da.delegated_actions IS NULL OR da.delegated_actions @> jsonb_build_array($4::text))
		   -- the delegator still stands (Governance audit N-02): a suspended
		   -- or terminated delegator's authority does not flow on through
		   -- their delegations
		   AND NOT EXISTS (SELECT 1 FROM principal_status_projection psp
		                    WHERE psp.principal_id = da.delegator_principal_id
		                      AND psp.tenant_id = da.tenant_id
		                      AND psp.status <> 'ACTIVE')`
	var out []domain.DelegationCeiling
	evaluate := func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, principalID, legalEntityID, tenantID, actionType)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c domain.DelegationCeiling
			if err := rows.Scan(&c.SourceDelegationID, &c.DelegatorPrincipalID, &c.LimitMinor, &c.LimitCurrency, &c.LimitQuantity); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	}
	// Same scoping as FindDelegatedActionsScoped: tenant RLS when the caller
	// is tenant-scoped, the read-only platform scope otherwise.
	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, evaluate)
	} else {
		err = s.withPlatformScope(ctx, evaluate)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// RevokeProjectedDelegation ends a projected delegation on an upstream
// authority.revoked or authority.expired event.
//
// Returns ErrDelegatedAuthorityNotFound when no projected row matches, which
// the consumer treats as already-handled rather than as an error: the event
// may be a redelivery of one already applied, or may name a delegation
// created before this projection existed. It never falls back to revoking a
// LOCALLY-authored row — source_delegation_id IS NOT NULL is in the
// predicate — because an upstream id colliding with a local delegation must
// not let one service revoke another's grant.
func (s *PgStore) RevokeProjectedDelegation(ctx context.Context, sourceService, sourceDelegationID, tenantID string, version int64) (*domain.DelegatedAuthority, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if sourceService == "" || sourceDelegationID == "" {
		return nil, domain.ErrProjectionSourceRequired
	}

	const query = `
		UPDATE delegated_authorities
		   SET revocation_status = 'REVOKED', source_version = GREATEST(source_version, $4)
		 WHERE source_service = $1
		   AND source_delegation_id = $2
		   AND source_delegation_id IS NOT NULL
		   AND tenant_id = $3::uuid
		   -- an end older than the projection (a replayed suspension after a
		   -- resume) must not end it again
		   AND source_version <= $4
		RETURNING ` + delegationColumns + `;`

	var d *domain.DelegatedAuthority
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		d, scanErr = scanDelegation(tx.QueryRow(ctx, query, sourceService, sourceDelegationID, tenantID, version))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrDelegatedAuthorityNotFound
		}
		s.log.Error("pg RevokeProjectedDelegation failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return d, nil
}

// FindDelegatedAuthorityByID looks up a delegation by its primary key —
// the pre-mutation fetch RevokeDelegatedAuthority's handler needs to
// verify the caller is the delegator before revoking (that check must
// happen BEFORE the transition, not after, same doctrine as
// secret-vault-integration-svc's RevokeLease).
// A delegation belonging to another tenant is reported as
// ErrDelegatedAuthorityNotFound, so a probe cannot distinguish "not yours"
// from "does not exist". The predicate is explicit rather than left to the
// policy: on the compose estate the service connects as a superuser, which
// bypasses row security entirely.
func (s *PgStore) FindDelegatedAuthorityByID(ctx context.Context, delegatedAuthorityID, tenantID string) (*domain.DelegatedAuthority, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	const query = `SELECT ` + delegationColumns + ` FROM delegated_authorities WHERE delegated_authority_id = $1 AND tenant_id = $2::uuid;`
	var d *domain.DelegatedAuthority
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		d, scanErr = scanDelegation(tx.QueryRow(ctx, query, delegatedAuthorityID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrDelegatedAuthorityNotFound
		}
		s.log.Error("pg FindDelegatedAuthorityByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return d, nil
}

// ListDelegatedAuthorities returns the tenant's delegations, live ones first.
//
// The read half of a write-only surface, for the same reason ListRoles exists:
// a delegation could be created and revoked by id, and never listed, so the
// register of "who is currently acting on whose behalf" — the question a
// delegation exists to answer — was unanswerable on this API.
//
// principalID, when given, matches a delegation where that principal is
// EITHER side. "Show me this person's delegations" means both the authority
// they have lent out and the authority they have been lent; splitting those
// into two filters would make the common question take two calls and invite a
// caller to ask only half of it.
//
// activeOnly applies the same three conditions the evaluation path applies —
// ACTIVE, started, not expired — rather than revocation_status alone. A
// delegation that has been superseded by its own effective_to grants nothing,
// and reporting it as active here while /v1/authorize treats it as expired
// would make the register disagree with the decisions.
//
// Projected rows (source_service set) are included. delegated-authority-svc
// is the authoritative owner of the lifecycle and this table is the evaluation
// read-model, so a projected delegation is exactly as load-bearing as a
// locally-authored one — see the consumer's doc comment.
func (s *PgStore) ListDelegatedAuthorities(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.DelegatedAuthority, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	const query = `
		SELECT ` + delegationColumns + `
		  FROM delegated_authorities
		 WHERE tenant_id = $1::uuid
		   AND ($2 = '' OR delegator_principal_id::text = $2 OR delegate_principal_id::text = $2)
		   AND (NOT $3::boolean OR (
		         revocation_status = 'ACTIVE'
		         AND effective_from <= now()
		         AND (effective_to IS NULL OR effective_to > now())
		       ))
		 ORDER BY (revocation_status = 'ACTIVE') DESC, created_at DESC
		 LIMIT 500;`

	var out []domain.DelegatedAuthority
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, tenantID, principalID, activeOnly)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			d, scanErr := scanDelegation(rows)
			if scanErr != nil {
				return scanErr
			}
			out = append(out, *d)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListDelegatedAuthorities failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

func (s *PgStore) RevokeDelegatedAuthority(ctx context.Context, delegatedAuthorityID, tenantID string) (*domain.DelegatedAuthority, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	current, err := s.FindDelegatedAuthorityByID(ctx, delegatedAuthorityID, tenantID)
	if err != nil {
		return nil, err
	}
	if current.RevocationStatus == "REVOKED" {
		return nil, domain.ErrInvalidTransition
	}

	// tenant_id in the WHERE as well as in the fetch above: the fetch proves
	// the row is ours, this keeps the write from touching anything else if the
	// two ever drift apart.
	const query = `
		UPDATE delegated_authorities
		SET revocation_status = 'REVOKED'
		WHERE delegated_authority_id = $1 AND tenant_id = $2::uuid
		RETURNING ` + delegationColumns + `;`

	var d *domain.DelegatedAuthority
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		d, scanErr = scanDelegation(tx.QueryRow(ctx, query, delegatedAuthorityID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrDelegatedAuthorityNotFound
		}
		s.log.Error("pg RevokeDelegatedAuthority failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return d, nil
}

// ── sod_rules ─────────────────────────────────────────────────────────────────

// sodRuleColumns / scanSoDRule: every read of a whole rule, so the 000036
// publication state travels with it.
const sodRuleColumns = `sod_rule_id, domain_code, action_a, action_b, conflict_type, jurisdiction_id, tenant_id, active_flag, created_at, version, ` + rulePublicationColumns

func scanSoDRule(row pgx.Row) (*domain.SoDRule, error) {
	r := &domain.SoDRule{}
	p := &r.RulePublication
	err := row.Scan(&r.SoDRuleID, &r.DomainCode, &r.ActionA, &r.ActionB, &r.ConflictType, &r.JurisdictionID, &r.TenantID, &r.ActiveFlag, &r.CreatedAt, &r.Version,
		&p.PublicationStatus, &p.PendingChange, &p.ChangeRequestedBy, &p.ChangeRequestedAt, &p.ChangeReason,
		&p.PublishedBy, &p.PublishedAt, &p.RejectedBy, &p.RejectedAt)
	return r, err
}

// CreateSoDRule records a REQUEST to publish a conflict rule (000036, AU-17):
// the rule is inactive and PENDING_APPROVAL until an independent holder of
// iam.sod_rule.publish approves it (DecideSoDRuleChange).
func (s *PgStore) CreateSoDRule(ctx context.Context, params domain.CreateSoDRuleParams) (*domain.SoDRule, error) {
	if params.SoDRuleID == "" {
		params.SoDRuleID = uuid.New().String()
	}

	const query = `
		INSERT INTO sod_rules (sod_rule_id, domain_code, action_a, action_b, conflict_type, jurisdiction_id, tenant_id,
			active_flag, publication_status, pending_change, change_requested_by, change_requested_at, change_reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, FALSE, 'PENDING_APPROVAL', 'PUBLISH', NULLIF($8, ''), NOW(), NULLIF($9, ''))
		RETURNING ` + sodRuleColumns + `;`

	var tenantID string
	if params.TenantID != nil {
		tenantID = *params.TenantID
	}
	var r *domain.SoDRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		r, scanErr = scanSoDRule(tx.QueryRow(ctx, query, params.SoDRuleID, params.DomainCode, params.ActionA, params.ActionB,
			params.ConflictType, params.JurisdictionID, params.TenantID, params.RequestedBy, params.Reason))
		return scanErr
	})
	if err != nil {
		s.log.Error("pg CreateSoDRule failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// ListSoDRules implements Store.
//
// `tenant_id IS NULL OR tenant_id = $1` mirrors sod_rules' own RLS policy
// from 000004 and CheckSoDConflict's predicate: a NULL tenant means a
// globally-applicable rule that binds every tenant. An operator has to see
// those, because they deny requests just as hard as the tenant's own and are
// the ones nobody in the tenant can edit.
func (s *PgStore) ListSoDRules(ctx context.Context, tenantID string) ([]domain.SoDRule, error) {
	const query = `
		SELECT ` + sodRuleColumns + `
		  FROM sod_rules
		 WHERE tenant_id IS NULL
		    OR tenant_id = NULLIF($1, '')::uuid
		 ORDER BY active_flag DESC, domain_code, action_a
		 LIMIT 500;`

	var out []domain.SoDRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, tenantID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			r, scanErr := scanSoDRule(rows)
			if scanErr != nil {
				return scanErr
			}
			out = append(out, *r)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListSoDRules failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// SetSoDRuleActive retires or reactivates a conflict rule. This is the ONLY
// way to stop an SoD rule denying.
//
// WHY THIS EXISTS. active_flag has been on sod_rules since the initial schema
// and CheckSoDConflict has always filtered on it (`WHERE active_flag`), so a
// false flag genuinely stops the rule denying. What was missing was any route
// that could set it: this service could create a conflict rule and never
// retire one. Every sibling object had a lifecycle — roles retire/reactivate,
// assignments and delegations revoke, and abac_rules gained retire/reactivate
// with 000010 — and this one, alone, could only be created.
//
// That asymmetry was the most consequential of the set. An SoD rule denies an
// action to EVERY principal holding the pair, immediately and tenant-wide, and
// a rule authored by mistake could not be undone through the API at all: the
// only remedies were a manual UPDATE against the table or deleting a row from
// an append-only control surface. This is the same defect SetRoleActive's
// comment describes for roles, left unfixed on the one object where the blast
// radius is widest.
//
// Idempotent, for SetRoleActive's reason: retiring an already-retired rule
// returns it unchanged rather than 409, because the caller's intent — this
// rule must not deny anything — is already satisfied, and a conflict would
// make a safe retry look like a failure.
//
// tenant_id = $3 with NO IS NULL branch, deliberately, exactly as
// SetABACRuleActive has it: retiring a PLATFORM-WIDE rule from one tenant's
// scope would let any single tenant disable a control binding every other one.
// Those are authored behind the platform-scope grant and must be retired the
// same way, so from a tenant scope they read as absent.
func (s *PgStore) SetSoDRuleActive(ctx context.Context, sodRuleID, tenantID string, active bool, expectedVersion int64) (*domain.SoDRule, error) {
	const query = `
		UPDATE sod_rules
		   SET active_flag = $2
		 WHERE sod_rule_id = $1 AND tenant_id = $3::uuid
		   AND ($4::bigint = 0 OR version = $4)
		RETURNING ` + sodRuleColumns + `;`

	var r *domain.SoDRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		r, scanErr = scanSoDRule(tx.QueryRow(ctx, query, sodRuleID, active, tenantID, expectedVersion))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, s.conflictOr(ctx, tenantID, expectedVersion,
				`SELECT 1 FROM sod_rules WHERE sod_rule_id = $1 AND tenant_id = $2::uuid`, sodRuleID, domain.ErrSoDRuleNotFound)
		}
		s.log.Error("pg SetSoDRuleActive failed", zap.Error(err), zap.String("sod_rule_id", sodRuleID), zap.Bool("active", active))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// ── abac_rules ───────────────────────────────────────────────────────────────

const abacRuleColumns = `abac_rule_id, tenant_id, rule_code, action_type, effect, attribute_key, operator, attribute_value, active_flag, created_at, created_by_principal_id, version, ` + rulePublicationColumns

func scanABACRule(row pgx.Row) (*domain.ABACRule, error) {
	r := &domain.ABACRule{}
	p := &r.RulePublication
	err := row.Scan(&r.ABACRuleID, &r.TenantID, &r.RuleCode, &r.ActionType, &r.Effect,
		&r.AttributeKey, &r.Operator, &r.AttributeValue, &r.ActiveFlag, &r.CreatedAt, &r.CreatedByPrincipalID, &r.Version,
		&p.PublicationStatus, &p.PendingChange, &p.ChangeRequestedBy, &p.ChangeRequestedAt, &p.ChangeReason,
		&p.PublishedBy, &p.PublishedAt, &p.RejectedBy, &p.RejectedAt)
	return r, err
}

// CreateABACRule declares one attribute condition.
//
// Effect and Operator are validated HERE as well as in the handler. The
// handler's check is what produces a 400 with a useful message; this one is
// what stops a row the evaluator cannot execute from existing at all,
// whichever path wrote it. An unevaluable condition on a deny-only layer
// denies the action for everybody, so the cheapest place to catch it is
// before it is stored.
func (s *PgStore) CreateABACRule(ctx context.Context, params domain.CreateABACRuleParams) (*domain.ABACRule, error) {
	if params.ABACRuleID == "" {
		params.ABACRuleID = uuid.New().String()
	}
	if params.Effect != domain.EffectRequire && params.Effect != domain.EffectForbid {
		return nil, domain.ErrUnsupportedABACEffect
	}
	operands, ok := domain.ABACOperators[params.Operator]
	if !ok {
		return nil, domain.ErrUnsupportedABACOperator
	}
	// A one-operand operator with no operand compares against nothing. Under
	// REQUIRE that denies every request for the action; under FORBID it
	// permits every one. Neither is what the author meant, and both are silent.
	if operands == 1 && (params.AttributeValue == nil || *params.AttributeValue == "") {
		return nil, domain.ErrABACOperandRequired
	}

	// Inserted as a REQUEST (000036, AU-17): inactive and PENDING_APPROVAL
	// until an independent holder of iam.policy.publish approves it.
	const query = `
		INSERT INTO abac_rules (abac_rule_id, tenant_id, rule_code, action_type, effect, attribute_key, operator, attribute_value, created_by_principal_id,
			active_flag, publication_status, pending_change, change_requested_by, change_requested_at, change_reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, FALSE, 'PENDING_APPROVAL', 'PUBLISH', NULLIF($9, ''), NOW(), NULLIF($10, ''))
		RETURNING ` + abacRuleColumns + `;`

	var tenantID string
	if params.TenantID != nil {
		tenantID = *params.TenantID
	}
	var r *domain.ABACRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		r, scanErr = scanABACRule(tx.QueryRow(ctx, query, params.ABACRuleID, params.TenantID, params.RuleCode,
			params.ActionType, params.Effect, params.AttributeKey, params.Operator, params.AttributeValue,
			params.CreatedByPrincipalID, params.Reason))
		return scanErr
	})
	if err != nil {
		// A duplicate rule_code in the same scope is a conflict, not an
		// outage — the two partial unique indexes from 000010 are what raise
		// it, one per scope.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, domain.ErrConflict
		}
		s.log.Error("pg CreateABACRule failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// SetABACRuleActive retires or reactivates a rule. Retiring is how a rule
// stops denying: active_flag is in FindABACRules' predicate, so the next
// evaluation ignores it. No hard delete, same as roles — the rule has to stay
// resolvable for any decision it already caused.
func (s *PgStore) SetABACRuleActive(ctx context.Context, abacRuleID, tenantID string, active bool, expectedVersion int64) (*domain.ABACRule, error) {
	// tenant_id = $3 with no IS NULL branch, deliberately: retiring a
	// PLATFORM-WIDE rule from a tenant's own scope would let one tenant
	// disable a control binding every other one. Those are authored behind the
	// platform-scope grant and must be retired the same way.
	const query = `
		UPDATE abac_rules
		   SET active_flag = $2
		 WHERE abac_rule_id = $1 AND tenant_id = $3::uuid
		   AND ($4::bigint = 0 OR version = $4)
		RETURNING ` + abacRuleColumns + `;`

	var r *domain.ABACRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		r, scanErr = scanABACRule(tx.QueryRow(ctx, query, abacRuleID, active, tenantID, expectedVersion))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, s.conflictOr(ctx, tenantID, expectedVersion,
				`SELECT 1 FROM abac_rules WHERE abac_rule_id = $1 AND tenant_id = $2::uuid`, abacRuleID, domain.ErrABACRuleNotFound)
		}
		s.log.Error("pg SetABACRuleActive failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return r, nil
}

// ListABACRules returns the rules that apply in tenantID scope: the tenant's
// own plus the platform-wide ones (tenant_id NULL), exactly the set
// FindABACRules evaluates against.
//
// Same reasoning as ListSoDRules: an operator has to see the platform-wide
// rules they cannot edit, because those deny just as hard and a denial
// attributable to a rule the console hides is unexplainable.
func (s *PgStore) ListABACRules(ctx context.Context, tenantID, actionType string) ([]domain.ABACRule, error) {
	const query = `
		SELECT ` + abacRuleColumns + `
		  FROM abac_rules
		 WHERE (tenant_id IS NULL OR tenant_id = NULLIF($1, '')::uuid)
		   AND ($2 = '' OR action_type = $2)
		 ORDER BY active_flag DESC, action_type, rule_code
		 LIMIT 500;`

	var out []domain.ABACRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, tenantID, actionType)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			r, scanErr := scanABACRule(rows)
			if scanErr != nil {
				return scanErr
			}
			out = append(out, *r)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListABACRules failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// FindABACRules returns the ACTIVE attribute conditions guarding actionType in
// tenantID scope — the evaluation read, called from /v1/authorize's layer 5.
//
// `tenant_id IS NULL OR tenant_id = $2` mirrors CheckSoDConflict's predicate
// and abac_rules' own policy: a NULL-tenant rule binds every tenant, so an
// empty tenantID narrows this to platform-wide rules only rather than matching
// nothing.
//
// Returning an empty slice is the overwhelmingly common case and the reason
// this layer costs nothing until somebody declares a rule.
func (s *PgStore) FindABACRules(ctx context.Context, actionType, tenantID string) ([]domain.ABACRule, error) {
	const query = `
		SELECT ` + abacRuleColumns + `
		  FROM abac_rules
		 WHERE active_flag
		   AND action_type = $1
		   AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid)
		 ORDER BY rule_code;`

	var out []domain.ABACRule
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, actionType, tenantID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			r, scanErr := scanABACRule(rows)
			if scanErr != nil {
				return scanErr
			}
			out = append(out, *r)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg FindABACRules failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// ── evaluation queries ───────────────────────────────────────────────────────

// FindGrantedActions unions permitted_actions from every currently-active
// role assignment + active bundle for (principalID, legalEntityID). A
// tenant-wide assignment (pra.legal_entity_id IS NULL) matches regardless
// of which legal entity is being evaluated.
//
// Scoped to tenantID when there is one, platform-scoped when there is not.
//
// This used to be platform-scoped unconditionally, on the reasoning that the
// caller of /v1/authorize "is not required to supply — and generally does not
// know — which tenant owns principalID". The handler contradicts that: it
// resolves a verified tenant scope from X-Tenant-Id immediately before calling
// this. What it did not do was pass it.
//
// The cost was a cross-tenant privilege escalation, measured on a faithful
// reproduction. A principal holding a TENANT-WIDE assignment
// (principal_role_assignments.legal_entity_id IS NULL) in tenant A, evaluated
// against a legal entity in tenant B:
//
//	role_code        | role_owner_tenant | permitted_actions
//	TENANT_B_VIEWER  | ...tenant B       | ["REPORT_VIEW"]
//	TENANT_A_ADMIN   | ...tenant A       | ["PAYROLL_RUN_FINALIZE","GL_JOURNAL_POST"]
//
// The IS NULL half of the assignment predicate matches regardless of entity,
// and platform scope made tenant A's role visible to join against — so
// /v1/authorize granted PAYROLL_RUN_FINALIZE in tenant B on the strength of a
// role belonging to tenant A. With the tenant installed instead, the same query
// returns only TENANT_B_VIEWER.
//
// The fallback stays because the warning in the old comment was also true: with
// neither a tenant installed nor platform scope, the same query returns zero
// rows, which would deny every authorization check platform-wide. Callers that
// do not yet forward X-Tenant-Id are on the pre-header calling convention, and
// resolveTenantScope already logs each one so they can be found and fixed.
// Removing this fallback is safe only once that log is silent.
func (s *PgStore) FindGrantedActions(ctx context.Context, principalID, legalEntityID, tenantID string) ([]string, string, error) {
	return s.FindGrantedActionsScoped(ctx, principalID, legalEntityID, tenantID, "", "")
}

// FindGrantedActionsScoped resolves permitted actions taking into account book_id and org_unit_id hierarchical dimensions.
// An assignment with book_id / org_unit_id NULL matches any book/unit in the entity (or tenant).
// If an assignment restricts to a specific book_id, it matches ONLY when that exact book_id is evaluated (Scenario A03).
func (s *PgStore) FindGrantedActionsScoped(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID string) ([]string, string, error) {
	const query = `
		SELECT r.role_code, pb.permitted_actions
		FROM principal_role_assignments pra
		JOIN roles r ON r.role_id = pra.role_id AND r.active_flag
		JOIN permission_bundles pb ON pb.role_id = r.role_id AND pb.active_flag
		WHERE pra.principal_id = $1
		  AND pra.approval_status = 'APPROVED' AND pra.suspended_at IS NULL
		  AND (pra.legal_entity_id = $2 OR (pra.legal_entity_id IS NULL AND $3 != ''))
		  AND ($3 = '' OR r.tenant_id::text = $3)
		  AND (pra.book_id IS NULL OR pra.book_id = NULLIF($4, '')::uuid)
		  AND (pra.org_unit_id IS NULL OR pra.org_unit_id = NULLIF($5, '')::uuid)
		  AND pra.effective_from <= NOW()
		  AND (pra.effective_to IS NULL OR pra.effective_to > NOW());`

	seen := map[string]bool{}
	var actions []string
	seenRole := map[string]bool{}
	var roleCodes []string

	evaluate := func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, principalID, legalEntityID, tenantID, bookID, orgUnitID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var roleCode string
			var rawActions []byte
			if err := rows.Scan(&roleCode, &rawActions); err != nil {
				return err
			}
			var bundleActions []string
			_ = json.Unmarshal(rawActions, &bundleActions)
			if !seenRole[roleCode] {
				seenRole[roleCode] = true
				roleCodes = append(roleCodes, roleCode)
			}
			for _, a := range bundleActions {
				if !seen[a] {
					seen[a] = true
					actions = append(actions, a)
				}
			}
		}
		return rows.Err()
	}

	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, evaluate)
	} else {
		err = s.withPlatformScope(ctx, evaluate)
	}
	if err != nil {
		s.log.Error("pg FindGrantedActionsScoped failed", zap.Error(err))
		return nil, "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	basis := ""
	if len(roleCodes) > 0 {
		basis = fmt.Sprintf("rbac:role=%s", roleCodes[0])
		for _, rc := range roleCodes[1:] {
			basis += "," + rc
		}
	}
	return actions, basis, nil
}

// FindDelegatedActions resolves active, non-expired delegations to
// principalID in legalEntityID, and returns the union of each delegator's
// own currently-granted actions — intersected with the delegation's own
// delegated_actions subset when it declares one. A tenant-wide delegation
// (legal_entity_id IS NULL) matches regardless of which legal entity is
// being evaluated.
//
// ── THIS LAYER GRANTED NOTHING AT ALL BEFORE 000008 ─────────────────────────
//
// The query below used to run on s.pool directly, outside both withRLS and
// withPlatformScope. 000006 had given delegated_authorities RLS with no
// app.platform_scope hatch, so a connection that installs neither setting
// matches no rows: current_setting returns NULL, the policy's NULLIF of it
// is NULL, and `tenant_id = NULL` is NULL, never true. Layer 2 of /v1/authorize
// therefore returned an empty action set for every request on any deployment
// where the policy actually binds — which is compose (DB_USER=zoiko_app,
// NOSUPERUSER NOBYPASSRLS) and Supabase (app_authorization) both.
//
// It failed CLOSED, which is why nothing broke visibly: a delegate was simply
// denied with basis `no_grant`, indistinguishable from having no delegation.
// Measured on Postgres 16.15 as a NOBYPASSRLS role with one ACTIVE, in-date,
// correctly-tenanted delegation present: 0 rows with neither setting, 1 row
// with app.tenant_id installed.
//
// The store-level tests did not catch it because they run as the migration
// user, and a superuser bypasses row security unconditionally.
//
// Which of the two branches below is load-bearing depends on the deployment,
// and it is worth being exact. On a default one the canonical input-contract
// middleware treats tenant_id as unconditionally mandatory and answers 401
// before this is reached, so the withRLS branch is the live path. The
// platform-scope branch serves observe mode — a documented migration state —
// and keeps this function's documented contract ("an empty tenant evaluates
// across tenants") true rather than silently returning nothing, which is
// precisely how the original defect survived review.
//
// ── ONE QUERY, NOT 1 + N ────────────────────────────────────────────────────
//
// This also used to run one transaction to list delegators and then a separate
// FindGrantedActions — itself another transaction — per delegator. Five
// delegators meant six transactions on the platform's hottest read path. The
// join below is one, inside one transaction, and returns the same set.
//
// ── THE DELEGATOR'S ROLES ARE BOUND TO THE DELEGATION'S OWN TENANT ──────────
//
// `r.tenant_id = da.tenant_id` is the predicate that makes this honest, and it
// is not redundant. When a tenant IS supplied, RLS plus the explicit tenant
// predicates already confine both sides to that tenant. When one is NOT — the
// fallback path, most callers — this whole query runs under platform scope,
// where roles and delegations from every tenant are visible; without this
// predicate a delegation made in tenant A would resolve against the
// delegator's roles in tenant B. That is exactly the cross-tenant escalation
// FindGrantedActions' own comment documents, arriving by a different route.
// delegated_authorities.tenant_id is NOT NULL since 000006, so the delegation
// always has a tenant to bind to.
//
// ── ACTION SUBSETS ARE HONOURED ─────────────────────────────────────────────
//
// scope_type has always accepted 'ACTION_SUBSET' and nothing ever read it, so
// a delegation recorded as a subset conferred the delegator's FULL authority.
// da.delegated_actions (000008) is the subset, and the CASE below intersects
// it with what the delegator actually holds. NULL means full authority, which
// is what every row written before 000008 means. A delegation can never
// confer an action its delegator does not hold — the intersection is with the
// delegator's live grants, resolved right here, not with a snapshot.
func (s *PgStore) FindDelegatedActions(ctx context.Context, principalID, legalEntityID, tenantID string) ([]string, string, error) {
	return s.FindDelegatedActionsScoped(ctx, principalID, legalEntityID, tenantID, "", "")
}

// FindGrantingAssignments names the assignments — and their roles — that confer
// actionType on principalID in this scope: the "assignment references" of
// ZS-IAM-001 §20, recorded on the decision so use is attributed to the
// assignment that actually granted it (access reviews' DORMANT signal, §24).
// Same predicates as FindGrantedActionsScoped, narrowed to the one action.
func (s *PgStore) FindGrantingAssignments(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID, actionType string) ([]domain.GrantingAssignment, error) {
	const query = `
		SELECT DISTINCT pra.principal_role_assignment_id::text, r.role_id::text, r.role_code
		  FROM principal_role_assignments pra
		  JOIN roles r ON r.role_id = pra.role_id AND r.active_flag
		  JOIN permission_bundles pb ON pb.role_id = r.role_id AND pb.active_flag
		 WHERE pra.principal_id = $1
		   AND pra.approval_status = 'APPROVED' AND pra.suspended_at IS NULL
		   AND (pra.legal_entity_id = $2 OR (pra.legal_entity_id IS NULL AND $3 != ''))
		   AND ($3 = '' OR r.tenant_id::text = $3)
		   AND (pra.book_id IS NULL OR pra.book_id = NULLIF($4, '')::uuid)
		   AND (pra.org_unit_id IS NULL OR pra.org_unit_id = NULLIF($5, '')::uuid)
		   AND pra.effective_from <= NOW()
		   AND (pra.effective_to IS NULL OR pra.effective_to > NOW())
		   AND pb.permitted_actions @> jsonb_build_array($6::text)
		 ORDER BY 1`
	var out []domain.GrantingAssignment
	run := func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, principalID, legalEntityID, tenantID, bookID, orgUnitID, actionType)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var g domain.GrantingAssignment
			if err := rows.Scan(&g.AssignmentID, &g.RoleID, &g.RoleCode); err != nil {
				return err
			}
			out = append(out, g)
		}
		return rows.Err()
	}
	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, run)
	} else {
		err = s.withPlatformScope(ctx, run)
	}
	if err != nil {
		s.log.Error("pg FindGrantingAssignments failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// FindDelegationSource names the delegation, and its delegator, that confers
// actionType on delegatePrincipalID in this scope — the delegation_id and
// on_behalf_of the decision record must carry (ZS-IAM-001 §11 attribution
// rule). Same predicates as FindDelegatedActionsScoped, narrowed to the one
// action; the oldest qualifying delegation wins, deterministically. Empty
// strings when none confers it.
func (s *PgStore) FindDelegationSource(ctx context.Context, delegatePrincipalID, legalEntityID, tenantID, bookID, orgUnitID, actionType string) (string, string, error) {
	const query = `
		SELECT da.delegator_principal_id, da.delegated_authority_id::text
		  FROM delegated_authorities da
		  JOIN principal_role_assignments pra ON pra.principal_id = da.delegator_principal_id
		  JOIN roles r ON r.role_id = pra.role_id AND r.active_flag
		  JOIN permission_bundles pb ON pb.role_id = r.role_id AND pb.active_flag
		 WHERE da.delegate_principal_id = $1
		   AND (da.legal_entity_id = $2 OR (da.legal_entity_id IS NULL AND $3 != ''))
		   AND ($3 = '' OR da.tenant_id::text = $3)
		   AND (da.book_id IS NULL OR da.book_id = NULLIF($4, '')::uuid)
		   AND (da.org_unit_id IS NULL OR da.org_unit_id = NULLIF($5, '')::uuid)
		   AND da.revocation_status = 'ACTIVE'
		   AND da.effective_from <= NOW()
		   AND (da.effective_to IS NULL OR da.effective_to > NOW())
		   AND r.tenant_id = da.tenant_id
		   AND pra.approval_status = 'APPROVED' AND pra.suspended_at IS NULL
		   AND (pra.legal_entity_id = $2 OR (pra.legal_entity_id IS NULL AND $3 != ''))
		   AND (pra.book_id IS NULL OR pra.book_id = NULLIF($4, '')::uuid)
		   AND (pra.org_unit_id IS NULL OR pra.org_unit_id = NULLIF($5, '')::uuid)
		   AND pra.effective_from <= NOW()
		   AND (pra.effective_to IS NULL OR pra.effective_to > NOW())
		   AND pb.permitted_actions @> jsonb_build_array($6::text)
		   AND (da.delegated_actions IS NULL OR da.delegated_actions @> jsonb_build_array($6::text))
		   -- the delegator still stands (Governance audit N-02): a suspended
		   -- or terminated delegator's authority does not flow on through
		   -- their delegations
		   AND NOT EXISTS (SELECT 1 FROM principal_status_projection psp
		                    WHERE psp.principal_id = da.delegator_principal_id
		                      AND psp.tenant_id = da.tenant_id
		                      AND psp.status <> 'ACTIVE')
		 ORDER BY da.created_at, da.delegated_authority_id
		 LIMIT 1;`
	var delegator, delegationID string
	run := func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, delegatePrincipalID, legalEntityID, tenantID, bookID, orgUnitID, actionType).Scan(&delegator, &delegationID)
	}
	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, run)
	} else {
		err = s.withPlatformScope(ctx, run)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		s.log.Error("pg FindDelegationSource failed", zap.Error(err))
		return "", "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return delegator, delegationID, nil
}

// FindDelegationFrom names the ACTIVE delegation from delegatorPrincipalID to
// delegatePrincipalID that confers actionType in this scope, with the same
// predicates as FindDelegationSource (the delegator must still hold the
// action and still stand). "" when there is none.
//
// The caller asks a narrower question than "does the delegate hold this by
// delegation": whether it holds it from THIS delegator — the assigned
// approver a workflow stage names. FindDelegatedActions' basis names only the
// first delegator, so a delegate holding delegations from two approvers was
// refused for the second (Governance audit, workflow row 23, 21 Oct 2026).
func (s *PgStore) FindDelegationFrom(ctx context.Context, delegatePrincipalID, delegatorPrincipalID, legalEntityID, tenantID, actionType string) (string, error) {
	const query = `
		SELECT da.delegated_authority_id::text
		  FROM delegated_authorities da
		  JOIN principal_role_assignments pra ON pra.principal_id = da.delegator_principal_id
		  JOIN roles r ON r.role_id = pra.role_id AND r.active_flag
		  JOIN permission_bundles pb ON pb.role_id = r.role_id AND pb.active_flag
		 WHERE da.delegate_principal_id = $1
		   AND da.delegator_principal_id = $5
		   AND (da.legal_entity_id = $2 OR (da.legal_entity_id IS NULL AND $3 != ''))
		   AND ($3 = '' OR da.tenant_id::text = $3)
		   AND da.revocation_status = 'ACTIVE'
		   AND da.effective_from <= NOW()
		   AND (da.effective_to IS NULL OR da.effective_to > NOW())
		   AND r.tenant_id = da.tenant_id
		   AND pra.approval_status = 'APPROVED' AND pra.suspended_at IS NULL
		   AND (pra.legal_entity_id = $2 OR (pra.legal_entity_id IS NULL AND $3 != ''))
		   AND pra.effective_from <= NOW()
		   AND (pra.effective_to IS NULL OR pra.effective_to > NOW())
		   AND pb.permitted_actions @> jsonb_build_array($4::text)
		   AND (da.delegated_actions IS NULL OR da.delegated_actions @> jsonb_build_array($4::text))
		   AND NOT EXISTS (SELECT 1 FROM principal_status_projection psp
		                    WHERE psp.principal_id = da.delegator_principal_id
		                      AND psp.tenant_id = da.tenant_id
		                      AND psp.status <> 'ACTIVE')
		 ORDER BY da.created_at, da.delegated_authority_id
		 LIMIT 1;`
	if domain.IsPrivilegedAction(actionType) {
		return "", nil // privileged actions are never delegable
	}
	var delegationID string
	run := func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, delegatePrincipalID, legalEntityID, tenantID, actionType, delegatorPrincipalID).Scan(&delegationID)
	}
	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, run)
	} else {
		err = s.withPlatformScope(ctx, run)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		s.log.Error("pg FindDelegationFrom failed", zap.Error(err))
		return "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return delegationID, nil
}

// FindDelegatedActionsScoped resolves delegations taking into account book_id and org_unit_id hierarchical dimensions.
func (s *PgStore) FindDelegatedActionsScoped(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID string) ([]string, string, error) {
	const query = `
		SELECT da.delegator_principal_id,
		       CASE
		         WHEN da.delegated_actions IS NULL THEN pb.permitted_actions
		         ELSE (
		           SELECT COALESCE(jsonb_agg(a), '[]'::jsonb)
		             FROM jsonb_array_elements(pb.permitted_actions) a
		            WHERE da.delegated_actions @> jsonb_build_array(a)
		         )
		       END AS effective_actions
		  FROM delegated_authorities da
		  JOIN principal_role_assignments pra
		    ON pra.principal_id = da.delegator_principal_id
		  JOIN roles r
		    ON r.role_id = pra.role_id AND r.active_flag
		  JOIN permission_bundles pb
		    ON pb.role_id = r.role_id AND pb.active_flag
		 WHERE da.delegate_principal_id = $1
		   AND (da.legal_entity_id = $2 OR (da.legal_entity_id IS NULL AND $3 != ''))
		   AND ($3 = '' OR da.tenant_id::text = $3)
		   AND (da.book_id IS NULL OR da.book_id = NULLIF($4, '')::uuid)
		   AND (da.org_unit_id IS NULL OR da.org_unit_id = NULLIF($5, '')::uuid)
		   AND da.revocation_status = 'ACTIVE'
		   AND da.effective_from <= NOW()
		   AND (da.effective_to IS NULL OR da.effective_to > NOW())
		   AND r.tenant_id = da.tenant_id
		   AND pra.approval_status = 'APPROVED' AND pra.suspended_at IS NULL
		   AND (pra.legal_entity_id = $2 OR (pra.legal_entity_id IS NULL AND $3 != ''))
		   AND (pra.book_id IS NULL OR pra.book_id = NULLIF($4, '')::uuid)
		   AND (pra.org_unit_id IS NULL OR pra.org_unit_id = NULLIF($5, '')::uuid)
		   AND pra.effective_from <= NOW()
		   AND (pra.effective_to IS NULL OR pra.effective_to > NOW())
		   -- the delegator still stands (Governance audit N-02): a suspended
		   -- or terminated delegator's authority does not flow on through
		   -- their delegations
		   AND NOT EXISTS (SELECT 1 FROM principal_status_projection psp
		                    WHERE psp.principal_id = da.delegator_principal_id
		                      AND psp.tenant_id = da.tenant_id
		                      AND psp.status <> 'ACTIVE')
		 ORDER BY da.delegator_principal_id;`

	seen := map[string]bool{}
	var actions []string
	var basis string

	evaluate := func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, principalID, legalEntityID, tenantID, bookID, orgUnitID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var delegator string
			var rawActions []byte
			if err := rows.Scan(&delegator, &rawActions); err != nil {
				return err
			}
			var bundleActions []string
			_ = json.Unmarshal(rawActions, &bundleActions)
			// ZS-IAM-001 §11: "protected privileges normally non-delegable".
			// A delegation of full authority (delegated_actions NULL) used to
			// carry the delegator's iam.* administration with it.
			delegable := bundleActions[:0]
			for _, a := range bundleActions {
				if !domain.IsPrivilegedAction(a) {
					delegable = append(delegable, a)
				}
			}
			bundleActions = delegable
			if len(bundleActions) > 0 && basis == "" {
				basis = fmt.Sprintf("delegated:from=%s", delegator)
			}
			for _, a := range bundleActions {
				if !seen[a] {
					seen[a] = true
					actions = append(actions, a)
				}
			}
		}
		return rows.Err()
	}

	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, evaluate)
	} else {
		err = s.withPlatformScope(ctx, evaluate)
	}
	if err != nil {
		s.log.Error("pg FindDelegatedActionsScoped failed", zap.Error(err))
		return nil, "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return actions, basis, nil
}

// CheckSoDConflict returns (conflictingAction, true, nil) if grantedActions
// already contains an action that an active sod_rules row pairs with
// candidateAction — checked in both directions (action_a/action_b are
// unordered from the caller's perspective).
func (s *PgStore) CheckSoDConflict(ctx context.Context, grantedActions []string, candidateAction, tenantID string) (string, bool, error) {
	if len(grantedActions) == 0 {
		return "", false, nil
	}

	// tenant_id IS NULL matches globally-applicable rules unconditionally.
	// NULLIF($2, '')::uuid turns an empty tenantID into SQL NULL, so the
	// tenant_id = ... half of the OR is simply never true when the caller
	// didn't supply a tenant — global-only matching, same as before this
	// column existed.
	const query = `
		SELECT action_a, action_b
		FROM sod_rules
		WHERE active_flag
		  AND (action_a = $1 OR action_b = $1)
		  AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid);`

	grantedSet := map[string]bool{}
	for _, a := range grantedActions {
		grantedSet[a] = true
	}

	var conflicting string
	var hasConflict bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, candidateAction, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var a, b string
			if err := rows.Scan(&a, &b); err != nil {
				return err
			}
			other := a
			if a == candidateAction {
				other = b
			}
			if grantedSet[other] {
				conflicting, hasConflict = other, true
				return nil
			}
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg CheckSoDConflict failed", zap.Error(err))
		return "", false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return conflicting, hasConflict, nil
}

// CheckOwnObjectSoD reports whether an active sod_rules row declares
// actionType a dynamic, own-object conflict — see
// domain.ConflictTypeOwnObjectForbidden. Unlike CheckSoDConflict, this is
// not a held-actions-pair lookup: it answers a single question, "does any
// rule forbid the same principal from both preparing and performing
// actionType on one object," independent of anything else the principal
// holds.
func (s *PgStore) CheckOwnObjectSoD(ctx context.Context, actionType, tenantID string) (bool, error) {
	const query = `
		SELECT 1
		FROM sod_rules
		WHERE active_flag
		  AND conflict_type = 'OWN_OBJECT_FORBIDDEN'
		  AND action_a = $1 AND action_b = $1
		  AND (tenant_id IS NULL OR tenant_id = NULLIF($2, '')::uuid)
		LIMIT 1;`

	var forbidden bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, actionType, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		forbidden = rows.Next()
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg CheckOwnObjectSoD failed", zap.Error(err))
		return false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return forbidden, nil
}

// ── access_decision_log retention ────────────────────────────────────────────
//
// These four call the maintenance helpers 000009 created and 000011 made
// callable. They run on the BARE POOL, not through withRLS or
// withPlatformScope, and that is deliberate: they are catalogue-level
// maintenance on the parent table, not reads or writes of tenant rows. There
// is no tenant to scope them to, and installing app.tenant_id would say there
// was.
//
// Both helpers are SECURITY DEFINER as of 000011, so the DDL inside executes
// as the table owner. Before that migration the create half answered
// "permission denied for schema public" and the detach half "must be owner of
// table access_decision_log" for every deployment whose DB_USER is not a
// superuser — which is every deployment that has flipped DB_USER, i.e. the
// intended configuration.

// retentionLockKey is the advisory-lock key the sweep serialises on.
//
// An arbitrary constant, chosen once and never derived from anything: an
// advisory lock is only a lock if every replica asks for the same number.
const retentionLockKey int64 = 0x2617_A017_0900_0001

// TryRetentionLock takes a SESSION-scoped advisory lock.
//
// Session-scoped rather than transaction-scoped because the sweep is several
// statements and some of them are DDL that the helpers run in their own
// contexts; a transaction-scoped lock would be released at the first commit
// inside them. The caller must release it — Runner.Sweep does, in a defer.
//
// pg_try_advisory_lock, not pg_advisory_lock: a replica that cannot get the
// lock should skip this sweep, not queue up behind another one. The work is
// idempotent and time-based, so skipping costs nothing and blocking would
// stack goroutines behind a stuck sweep.
func (s *PgStore) TryRetentionLock(ctx context.Context) (bool, error) {
	var locked bool
	if err := s.pool.QueryRow(ctx, `SELECT pg_try_advisory_lock($1);`, retentionLockKey).Scan(&locked); err != nil {
		return false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return locked, nil
}

// ReleaseRetentionLock releases the lock TryRetentionLock took.
//
// A false return from pg_advisory_unlock means this session did not hold it,
// which is a bug in the caller rather than a database problem — logged by the
// caller, not turned into an error here, because failing a sweep that already
// did its work would be the wrong response.
func (s *PgStore) ReleaseRetentionLock(ctx context.Context) error {
	var released bool
	if err := s.pool.QueryRow(ctx, `SELECT pg_advisory_unlock($1);`, retentionLockKey).Scan(&released); err != nil {
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if !released {
		s.log.Warn("pg ReleaseRetentionLock: this session did not hold the lock")
	}
	return nil
}

// PurgePublishedOutbox deletes outbox rows the relay published longer ago than
// olderThan (000031; Governance audit N-14). Pending rows are never touched.
func (s *PgStore) PurgePublishedOutbox(ctx context.Context, olderThan time.Duration) (int64, error) {
	var n int64
	if err := s.pool.QueryRow(ctx, `SELECT authz_purge_published_outbox(make_interval(secs => $1));`,
		olderThan.Seconds()).Scan(&n); err != nil {
		return 0, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return n, nil
}

// PurgeIdempotencyKeys deletes Idempotency-Key records older than olderThan,
// across every tenant (000031; N-14). A retry after that window executes anew.
func (s *PgStore) PurgeIdempotencyKeys(ctx context.Context, olderThan time.Duration) (int64, error) {
	var n int64
	if err := s.pool.QueryRow(ctx, `SELECT authz_purge_idempotency_keys(make_interval(secs => $1));`,
		olderThan.Seconds()).Scan(&n); err != nil {
		return 0, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return n, nil
}

// EnsureAccessDecisionPartition creates the monthly partition covering month.
//
// Idempotent by the function's own contract: a partition that exists is
// returned unchanged rather than being an error, so this is safe to call on
// every sweep for every month in the runway.
func (s *PgStore) EnsureAccessDecisionPartition(ctx context.Context, month time.Time) (string, error) {
	var name string
	err := s.pool.QueryRow(ctx,
		`SELECT create_access_decision_log_partition($1::date);`,
		month.Format("2006-01-02"),
	).Scan(&name)
	if err != nil {
		s.log.Error("pg EnsureAccessDecisionPartition failed",
			zap.String("month", month.Format("2006-01")), zap.Error(err))
		return "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return name, nil
}

// DetachAccessDecisionPartitionsBefore detaches every monthly partition whose
// range ends on or before cutoff, returning what it detached.
//
// DETACH, never DELETE or DROP: the rows stay in an ordinary table so the log
// remains append-only and an operator archives them deliberately. The default
// partition is never detached — that is enforced in the function, not here,
// because it is a property of the retention contract rather than of this
// caller.
func (s *PgStore) DetachAccessDecisionPartitionsBefore(ctx context.Context, cutoff time.Time) ([]retention.Detached, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT partition_name, row_count FROM detach_access_decision_log_partitions_before($1::date);`,
		cutoff.Format("2006-01-02"),
	)
	if err != nil {
		s.log.Error("pg DetachAccessDecisionPartitionsBefore failed",
			zap.String("cutoff", cutoff.Format("2006-01-02")), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	defer rows.Close()

	var out []retention.Detached
	for rows.Next() {
		var d retention.Detached
		if err := rows.Scan(&d.PartitionName, &d.RowCount); err != nil {
			return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}

// ── access_decision_log ──────────────────────────────────────────────────────

const accessDecisionColumns = `access_decision_id, principal_id, legal_entity_id, action_type, decision_outcome, decision_basis, tenant_id, correlation_id, decided_at,
	decision, policy_set_version, obligations, reason_codes, matched_grants, resource_type, resource_id, resource_version,
	attributes_digest, session_assurance, on_behalf_of, delegation_id, expires_at, session_kind, session_id::text`

func scanAccessDecision(row pgx.Row) (*domain.AccessDecisionLog, error) {
	d := &domain.AccessDecisionLog{}
	var decision, psv, rType, rID, rVer, digest, assurance, obo, delegationID, sessionKind, sessionID *string
	var obligations, reasonCodes, grants []byte
	err := row.Scan(&d.AccessDecisionID, &d.PrincipalID, &d.LegalEntityID, &d.ActionType,
		&d.DecisionOutcome, &d.DecisionBasis, &d.TenantID, &d.CorrelationID, &d.DecidedAt,
		&decision, &psv, &obligations, &reasonCodes, &grants, &rType, &rID, &rVer,
		&digest, &assurance, &obo, &delegationID, &d.ExpiresAt, &sessionKind, &sessionID)
	if err != nil {
		return d, err
	}
	d.SessionKind, d.SessionID = deref(sessionKind), deref(sessionID)
	d.Decision, d.PolicySetVersion = deref(decision), deref(psv)
	d.ResourceType, d.ResourceID, d.ResourceVersion = deref(rType), deref(rID), deref(rVer)
	d.AttributesDigest, d.SessionAssurance = deref(digest), deref(assurance)
	d.OnBehalfOf, d.DelegationID = deref(obo), deref(delegationID)
	d.Obligations, d.ReasonCodes, d.MatchedGrants = jsonStrings(obligations), jsonStrings(reasonCodes), jsonStrings(grants)
	return d, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// jsonStrings decodes a JSONB string array, never returning nil so the API
// answers [] rather than null.
func jsonStrings(raw []byte) []string {
	out := []string{}
	_ = json.Unmarshal(raw, &out)
	return out
}

func jsonArray(v []string) []byte {
	if v == nil {
		v = []string{}
	}
	b, _ := json.Marshal(v)
	return b
}

func nullIfEmpty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// RecordAccessDecision appends the decision artifact for one evaluation.
//
// params.TenantID is written as SQL NULL when empty, which is the honest
// record of a caller that supplied no tenant - see
// domain.RecordAccessDecisionParams.TenantID for why /v1/authorize cannot
// simply require one. The insert runs inside withRLS so the WITH CHECK on
// access_decision_log's policy has a value to test; that policy admits a NULL
// tenant_id deliberately, and the read path below is what keeps a NULL-tenant
// row from being served to an arbitrary tenant.
const insertOutboxSQL = `
	INSERT INTO outbox_events (event_type, message_key, message_value, tenant_id)
	VALUES ($1, $2, $3, NULLIF($4, '')::uuid);`

// EmitEvent writes one event to the outbox on its own, for a command that has
// no other state change to commit it with.
func (s *PgStore) EmitEvent(ctx context.Context, m domain.OutboxMessage) error {
	err := s.withRLS(ctx, m.TenantID, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, insertOutboxSQL, m.EventType, m.Key, m.Value, m.TenantID)
		return e
	})
	if err != nil {
		s.log.Error("pg EmitEvent failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

func (s *PgStore) RecordAccessDecision(ctx context.Context, params domain.RecordAccessDecisionParams) (*domain.AccessDecisionLog, error) {
	const query = `
		INSERT INTO access_decision_log (principal_id, legal_entity_id, action_type, decision_outcome, decision_basis, correlation_id, tenant_id,
			decision, policy_set_version, obligations, reason_codes, matched_grants, resource_type, resource_id, resource_version,
			attributes_digest, session_assurance, on_behalf_of, delegation_id, expires_at, session_kind, session_id)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, '')::uuid,
			$8, (SELECT 'cfg.' || COALESCE(max(history_id), 0) FROM authz_config_history), $9, $10, $11, $12, $13, $14,
			$15, $16, $17, $18, $19, $20, NULLIF($21, '')::uuid)
		RETURNING ` + accessDecisionColumns + `;`

	var d *domain.AccessDecisionLog
	err := s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		d, scanErr = scanAccessDecision(tx.QueryRow(ctx, query,
			params.PrincipalID, params.LegalEntityID, params.ActionType,
			params.Outcome, params.Basis, params.CorrelationID, params.TenantID,
			nullIfEmpty(params.Decision), jsonArray(params.Obligations), jsonArray(params.ReasonCodes), jsonArray(params.MatchedGrants),
			nullIfEmpty(params.ResourceType), nullIfEmpty(params.ResourceID), nullIfEmpty(params.ResourceVersion),
			nullIfEmpty(params.AttributesDigest), nullIfEmpty(params.SessionAssurance), nullIfEmpty(params.OnBehalfOf),
			nullIfEmpty(params.DelegationID), params.ExpiresAt, nullIfEmpty(params.SessionKind), params.SessionID))
		if scanErr != nil {
			return scanErr
		}
		// DL-3: a DENY or REQUIRE_APPROVAL is also queued for the governance
		// ledger, in this transaction — unless it is a probe, which stays in
		// access_decision_log only (15 Dec 2026, F1).
		if s.ledger != nil && !params.SkipLedgerRelay {
			rec, buildErr := s.ledger(*d)
			if buildErr != nil {
				return buildErr
			}
			if rec != nil {
				enqueue := func() error { return decisionledger.Enqueue(ctx, tx, *rec) }
				if s.denyCollapse > 0 && rec.Outcome == domain.CanonicalDecisionDeny {
					enqueue = func() error { return enqueueCollapsed(ctx, tx, *rec, d.PrincipalID, s.denyCollapse) }
				}
				if err := enqueue(); err != nil {
					return err
				}
			}
		}
		if params.Events == nil {
			return nil
		}
		// Same transaction: the decision and its events commit together or
		// not at all.
		msgs, buildErr := params.Events(*d)
		if buildErr != nil {
			return buildErr
		}
		for _, m := range msgs {
			if _, insErr := tx.Exec(ctx, insertOutboxSQL, m.EventType, m.Key, m.Value, m.TenantID); insErr != nil {
				return insErr
			}
		}
		return nil
	})
	if err != nil {
		s.log.Error("pg RecordAccessDecision failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return d, nil
}

// FindAccessDecisionByID reads one decision, scoped to tenantID.
//
// The explicit tenant_id predicate is the control here, not the RLS policy:
// the policy admits NULL-tenant rows (it has to, so RecordAccessDecision can
// write one), and this predicate is what excludes them. Before this, the read
// carried no tenant or entity predicate at all and the route required no
// authentication, so decision ids could be walked to read every tenant's
// principal_id / legal_entity_id / action_type / decision_basis - including
// the sod:conflict_with basis, which names where the SoD tripwires are.
//
// A row belonging to another tenant, and a row recorded with no tenant, are
// both reported as ErrAccessDecisionNotFound - the handler answers 404, so a
// probe cannot distinguish "not yours" from "does not exist".
func (s *PgStore) FindAccessDecisionByID(ctx context.Context, accessDecisionID, tenantID string) (*domain.AccessDecisionLog, error) {
	const query = `
		SELECT ` + accessDecisionColumns + `
		FROM access_decision_log
		WHERE access_decision_id = $1 AND tenant_id = $2::uuid;`

	var d *domain.AccessDecisionLog
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		d, scanErr = scanAccessDecision(tx.QueryRow(ctx, query, accessDecisionID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrAccessDecisionNotFound
		}
		s.log.Error("pg FindAccessDecisionByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return d, nil
}

// ListAccessDecisions reads a page of the decision log, newest first, scoped
// to tenantID.
//
// This is the read that makes "denials must be evidentially retrievable" (Doc
// 03 §8.3) true. See domain.ListAccessDecisionsParams for why retrieval by
// primary key was not enough.
//
// ── TENANT SCOPE ────────────────────────────────────────────────────────────
//
// tenantID is a separate argument and NOT a member of params, deliberately: it
// comes from the caller's verified X-Tenant-Id and every other value in params
// comes from the query string. Putting them in one struct is how a filter field
// eventually gets populated from user input and widens the scope. The explicit
// `tenant_id = $1::uuid` predicate is the control, exactly as in
// FindAccessDecisionByID — the RLS policy admits NULL-tenant rows because
// RecordAccessDecision has to be able to write one, so the predicate is what
// excludes them.
//
// A tenantless read is therefore refused rather than served unscoped. That is a
// deliberate difference from FindGrantedActions, which does have a tenantless
// fallback: an evaluation must answer for a caller that sends no tenant, but
// nobody has to be able to READ the whole platform's audit trail, and the
// console — the only caller of this method — always has a verified tenant.
//
// ── KEYSET PAGINATION ───────────────────────────────────────────────────────
//
// ORDER BY (decided_at, access_decision_id) DESC with a strict row-value
// comparison against the cursor. The row-value form `(a, b) < ($x, $y)` is one
// index-friendly predicate rather than the three-way OR expansion, and it gets
// the tie-breaking right on a table where two decisions genuinely can share a
// timestamp. See domain.AccessDecisionCursor for why OFFSET is wrong here.
//
// One extra row is fetched beyond the limit to decide whether a next cursor
// exists, and dropped before returning. The alternative — a COUNT(*) over the
// filtered set — is a second full scan of the largest table on the platform to
// answer a question the page boundary already contains.
func (s *PgStore) ListAccessDecisions(ctx context.Context, tenantID string, params domain.ListAccessDecisionsParams) (*domain.AccessDecisionPage, error) {
	if strings.TrimSpace(tenantID) == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	limit := params.Limit
	if limit <= 0 {
		limit = domain.DefaultAccessDecisionPageSize
	}
	if limit > domain.MaxAccessDecisionPageSize {
		limit = domain.MaxAccessDecisionPageSize
	}

	// The '' / NULL sentinels keep this one prepared statement rather than
	// sixty-four assembled ones, and every value below is a real bound
	// parameter — nothing here is concatenated from input.
	//
	// $7/$8 are the cursor. $9 is the "no cursor" flag rather than a NULL
	// comparison, because a row-value comparison against NULL yields NULL
	// (not TRUE), which would return an empty first page for every caller who
	// did not pass a cursor.
	const query = `
		SELECT ` + accessDecisionColumns + `
		  FROM access_decision_log
		 WHERE tenant_id = $1::uuid
		   AND ($2 = '' OR principal_id = $2)
		   AND ($3 = '' OR decision_outcome = $3)
		   AND ($4 = '' OR action_type = $4)
		   AND ($5 = '' OR legal_entity_id = NULLIF($5, '')::uuid)
		   AND ($6::timestamptz IS NULL OR decided_at >= $6)
		   AND ($7::timestamptz IS NULL OR decided_at <  $7)
		   AND ($10 OR (decided_at, access_decision_id) < ($8::timestamptz, $9::uuid))
		   AND ($12 = '' OR session_id = NULLIF($12, '')::uuid)
		 ORDER BY decided_at DESC, access_decision_id DESC
		 LIMIT $11;`

	var cursorAt any
	var cursorID any
	noCursor := params.Cursor.IsZero()
	if !noCursor {
		cursorAt = params.Cursor.DecidedAt
		cursorID = params.Cursor.AccessDecisionID
	}

	out := make([]domain.AccessDecisionLog, 0, limit)
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query,
			tenantID,
			params.PrincipalID,
			params.Outcome,
			params.ActionType,
			params.LegalEntityID,
			params.DecidedFrom,
			params.DecidedTo,
			cursorAt,
			cursorID,
			noCursor,
			// One more than asked for: the extra row is the existence proof
			// for a next page and is discarded below.
			limit+1,
			params.SessionID,
		)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()
		for rows.Next() {
			// The shared scanner: accessDecisionColumns grew the evidence
			// columns (000023), and a hand-listed Scan here broke the read.
			d, scanErr := scanAccessDecision(rows)
			if scanErr != nil {
				return scanErr
			}
			out = append(out, *d)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListAccessDecisions failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	page := &domain.AccessDecisionPage{}
	if len(out) > limit {
		last := out[limit-1]
		page.NextCursor = domain.AccessDecisionCursor{
			DecidedAt:        last.DecidedAt,
			AccessDecisionID: last.AccessDecisionID,
		}.Encode()
		out = out[:limit]
	}
	page.Decisions = out
	return page, nil
}

// ── principal_status_projection ──────────────────────────────────────────────

// ProjectPrincipalStatus upserts one principal's status from
// identity-context-svc's principal.status.changed event.
//
// An UPSERT on (tenant_id, principal_id) rather than an append: a status is a
// current value, not a history, and the broker redelivers. An INSERT per
// delivery would either violate the primary key or — with a surrogate key —
// leave the gate reading whichever duplicate the planner returned first.
//
// The row is only advanced when the incoming event is not OLDER than what is
// already stored, which matters because Kafka guarantees order within a
// partition and this consumer reads a topic partitioned by principal at best.
// A replay of an old SUSPENDED after a newer ACTIVE would otherwise re-suspend
// a reinstated principal, silently, and the only symptom would be a person
// unable to work. status_changed_at is the comparison when upstream supplied
// one; when it did not, the write proceeds, because refusing on a missing field
// would make an event with no timestamp permanently unappliable.
func (s *PgStore) ProjectPrincipalStatus(ctx context.Context, params domain.ProjectPrincipalStatusParams) (*domain.PrincipalStatusProjection, error) {
	if strings.TrimSpace(params.TenantID) == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if strings.TrimSpace(params.PrincipalID) == "" || strings.TrimSpace(params.Status) == "" {
		return nil, domain.ErrPrincipalStatusIncomplete
	}

	const query = `
		INSERT INTO principal_status_projection
		    (principal_id, tenant_id, status, source_service, status_changed_at)
		VALUES ($1, $2::uuid, $3, $4, $5)
		ON CONFLICT (tenant_id, principal_id) DO UPDATE
		   SET status            = EXCLUDED.status,
		       source_service    = EXCLUDED.source_service,
		       status_changed_at = EXCLUDED.status_changed_at,
		       projected_at      = NOW()
		 WHERE principal_status_projection.status_changed_at IS NULL
		    OR EXCLUDED.status_changed_at IS NULL
		    OR EXCLUDED.status_changed_at >= principal_status_projection.status_changed_at
		RETURNING principal_id, tenant_id, status, source_service, status_changed_at, projected_at;`

	var p *domain.PrincipalStatusProjection
	err := s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, params.PrincipalID, params.TenantID,
			params.Status, params.SourceService, params.StatusChangedAt)
		var got domain.PrincipalStatusProjection
		if scanErr := row.Scan(&got.PrincipalID, &got.TenantID, &got.Status,
			&got.SourceService, &got.StatusChangedAt, &got.ProjectedAt); scanErr != nil {
			return scanErr
		}
		p = &got
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The DO UPDATE ... WHERE was not satisfied: a newer status is
			// already stored, so this event is stale. Not an error — the
			// outcome the stream is converging on already holds.
			return nil, domain.ErrPrincipalStatusStale
		}
		s.log.Error("pg ProjectPrincipalStatus failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return p, nil
}

// FindPrincipalStatus answers layer 0 of /v1/authorize: is this principal
// still an active principal?
//
// ── ABSENCE IS NOT AN ERROR ─────────────────────────────────────────────────
//
// No row returns (PrincipalStatusActive, nil). The projection ships empty, so
// on any deployment that has not yet seen a status event this method answers
// ACTIVE for everybody and the gate changes no outcome — see
// domain.PrincipalStatusProjection for why fail-open is right for this one
// layer and nowhere else in this service.
//
// ── THE TENANTLESS CALLER ───────────────────────────────────────────────────
//
// 86 of this endpoint's 111 callers send no X-Tenant-Id. A gate that only
// applied to the other 25 would be escapable by omitting a header, so a
// tenantless call reads by principal alone, under app.platform_scope (the hatch
// 000013's policy carries for exactly this read), and takes the MOST
// RESTRICTIVE row: `ORDER BY (status <> 'ACTIVE') DESC` puts any non-active row
// first. A principal suspended in one tenant is therefore suspended for a
// caller that names none, which is the fail-closed direction and the only
// defensible one — the alternative is a bypass.
//
// A tenant-scoped call reads that tenant's row only. A suspension in tenant A
// does not deny in tenant B, because identity-context-svc publishes standing
// per tenant and cross-tenant denial would be this service inventing a policy
// the authoritative service did not state.
func (s *PgStore) FindPrincipalStatus(ctx context.Context, principalID, tenantID string) (string, error) {
	if strings.TrimSpace(principalID) == "" {
		return domain.PrincipalStatusActive, nil
	}

	const scoped = `
		SELECT status
		  FROM principal_status_projection
		 WHERE tenant_id = $2::uuid AND principal_id = $1;`

	// Most-restrictive-first, so a principal with standing in several tenants
	// is gated by any tenant that has suspended them.
	const unscoped = `
		SELECT status
		  FROM principal_status_projection
		 WHERE principal_id = $1
		 ORDER BY (status <> '` + domain.PrincipalStatusActive + `') DESC
		 LIMIT 1;`

	var status string
	var err error
	if strings.TrimSpace(tenantID) == "" {
		err = s.withPlatformScope(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, unscoped, principalID).Scan(&status)
		})
	} else {
		err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, scoped, principalID, tenantID).Scan(&status)
		})
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.PrincipalStatusActive, nil
		}
		// A MISSING TABLE is a store error, not ACTIVE. It used to answer
		// ACTIVE so 000013 could be reverted on a live service, which meant a
		// schema problem silently switched off the suspension control for
		// every principal — a fail-open the Governance Control Plane forbids
		// (invariant #3). Reverting 000013 now means redeploying a build that
		// does not read it.
		if isUndefinedTable(err) {
			s.log.Error("principal_status_projection is absent — refusing to evaluate; apply migration 000013",
				zap.String("principal_id", principalID))
		}
		s.log.Error("pg FindPrincipalStatus failed", zap.Error(err))
		return "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return status, nil
}

// FindEntityStatus returns the projected status of a legal entity, or "" when
// tenant-entity-registry-svc has published none for it.
func (s *PgStore) FindEntityStatus(ctx context.Context, legalEntityID, tenantID string) (string, error) {
	if strings.TrimSpace(legalEntityID) == "" || !validUUID(legalEntityID) {
		return "", nil
	}
	const scoped = `SELECT status FROM entity_status_projection WHERE legal_entity_id = $1::uuid AND tenant_id = $2::uuid;`
	const unscoped = `SELECT status FROM entity_status_projection WHERE legal_entity_id = $1::uuid
		ORDER BY status_changed_at DESC LIMIT 1;`
	var status string
	var err error
	if strings.TrimSpace(tenantID) == "" {
		err = s.withPlatformScope(ctx, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, unscoped, legalEntityID).Scan(&status)
		})
	} else {
		err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, scoped, legalEntityID, tenantID).Scan(&status)
		})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		s.log.Error("pg FindEntityStatus failed", zap.Error(err))
		return "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return status, nil
}

// FindEntityTenant returns the tenant tenant-entity-registry-svc says owns a
// legal entity, or "" when it has published nothing for it. Read at platform
// scope: "whose entity is this?" is the question, so the caller's tenant
// cannot be the filter.
func (s *PgStore) FindEntityTenant(ctx context.Context, legalEntityID string) (string, error) {
	if strings.TrimSpace(legalEntityID) == "" || !validUUID(legalEntityID) {
		return "", nil
	}
	const q = `SELECT tenant_id::text FROM entity_status_projection WHERE legal_entity_id = $1::uuid;`
	var tenantID string
	err := s.withPlatformScope(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, q, legalEntityID).Scan(&tenantID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		s.log.Error("pg FindEntityTenant failed", zap.Error(err))
		return "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return tenantID, nil
}

// FindPrincipalTenants lists the tenants in which a principal holds anything:
// a live approved assignment of a tenant role, a live delegation to them, or
// an identity standing. These are the only tenants whose grants could answer
// a question the caller sent without a tenant, so they are the candidates
// resolveTenantScope checks with the registry.
func (s *PgStore) FindPrincipalTenants(ctx context.Context, principalID string) ([]string, error) {
	const q = `
		SELECT r.tenant_id::text
		  FROM principal_role_assignments pra
		  JOIN roles r ON r.role_id = pra.role_id
		 WHERE pra.principal_id = $1 AND r.tenant_id IS NOT NULL
		   AND pra.approval_status = 'APPROVED' AND pra.suspended_at IS NULL
		   AND pra.effective_from <= NOW() AND (pra.effective_to IS NULL OR pra.effective_to > NOW())
		UNION
		SELECT tenant_id::text FROM delegated_authorities
		 WHERE delegate_principal_id = $1 AND tenant_id IS NOT NULL AND revocation_status = 'ACTIVE'
		   AND effective_from <= NOW() AND (effective_to IS NULL OR effective_to > NOW())
		UNION
		SELECT tenant_id::text FROM principal_status_projection WHERE principal_id = $1
		LIMIT 50;`
	var tenants []string
	err := s.withPlatformScope(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, principalID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t string
			if err := rows.Scan(&t); err != nil {
				return err
			}
			tenants = append(tenants, t)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg FindPrincipalTenants failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return tenants, nil
}

// ProjectEntityStatus upserts an entity's status; an event older than the
// projected one changes nothing (the broker may redeliver out of order).
func (s *PgStore) ProjectEntityStatus(ctx context.Context, p domain.ProjectEntityStatusParams) error {
	const q = `
		INSERT INTO entity_status_projection (legal_entity_id, tenant_id, status, status_changed_at)
		VALUES ($1::uuid, $2::uuid, $3, $4)
		ON CONFLICT (legal_entity_id) DO UPDATE
		   SET status = EXCLUDED.status, status_changed_at = EXCLUDED.status_changed_at, tenant_id = EXCLUDED.tenant_id
		 WHERE entity_status_projection.status_changed_at <= EXCLUDED.status_changed_at;`
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, q, p.LegalEntityID, p.TenantID, p.Status, p.StatusChangedAt)
		return e
	})
	if err != nil {
		s.log.Error("pg ProjectEntityStatus failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// validUUID reports whether v parses as a UUID; a non-UUID entity id (a
// synthetic platform scope in a test, say) has no registry status.
func validUUID(v string) bool {
	_, err := uuid.Parse(v)
	return err == nil
}

// isUndefinedTable reports whether err is Postgres 42P01 (undefined_table).
// Matched on the SQLSTATE rather than on the message, which is localised.
func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// ── Privileged Access Management (ZS-IAM-001 §13 & §21) ─────────────────────

const privilegedSessionColumns = `session_id, tenant_id, principal_id, requested_actions, ticket_ref, reason, status, duration_seconds, expires_at, created_at, revoked_at, revoked_by,
	requested_by, resource_scope, target_environment, high_impact, approved_by, approved_at, review_status, reviewed_by, reviewed_at, review_notes,
	requester_assurance, requester_authn_at, requester_identity_session, approver_assurance, approver_authn_at, approver_identity_session,
	record_version`

func scanPrivilegedSession(row pgx.Row) (*domain.PrivilegedSession, error) {
	var ps domain.PrivilegedSession
	var tenantUUID, sessionUUID uuid.UUID
	var reqAssurance, reqSession, apprAssurance, apprSession *string
	var reqAuthnAt, apprAuthnAt *time.Time
	err := row.Scan(
		&sessionUUID,
		&tenantUUID,
		&ps.PrincipalID,
		&ps.RequestedActions,
		&ps.TicketRef,
		&ps.Reason,
		&ps.Status,
		&ps.DurationSeconds,
		&ps.ExpiresAt,
		&ps.CreatedAt,
		&ps.RevokedAt,
		&ps.RevokedBy,
		&ps.RequestedBy,
		&ps.ResourceScope,
		&ps.TargetEnvironment,
		&ps.HighImpact,
		&ps.ApprovedBy,
		&ps.ApprovedAt,
		&ps.ReviewStatus,
		&ps.ReviewedBy,
		&ps.ReviewedAt,
		&ps.ReviewNotes,
		&reqAssurance, &reqAuthnAt, &reqSession,
		&apprAssurance, &apprAuthnAt, &apprSession,
		&ps.RecordVersion,
	)
	if err != nil {
		return nil, err
	}
	ps.RequesterStepUp = stepUpEvidence(reqAssurance, reqAuthnAt, reqSession)
	ps.ApproverStepUp = stepUpEvidence(apprAssurance, apprAuthnAt, apprSession)
	ps.SessionID = sessionUUID.String()
	ps.TenantID = tenantUUID.String()
	return &ps, nil
}

func (s *PgStore) CreatePrivilegedSession(ctx context.Context, params domain.CreatePrivilegedSessionParams) (*domain.PrivilegedSession, error) {
	if params.TenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if params.PrincipalID == "" || params.TicketRef == "" || params.Reason == "" {
		return nil, domain.ErrPrivilegedSessionIncomplete
	}

	durationSec, err := sessionDuration(params.DurationSeconds, 3600, params.MaxDurationSeconds, 86400)
	if err != nil {
		return nil, err
	}

	expiresAt := time.Now().UTC().Add(time.Duration(durationSec) * time.Second)

	actions := params.RequestedActions
	if actions == nil {
		actions = []string{}
	}

	// A high-impact request grants nothing until an independent approver
	// approves it (§13); its clock starts at approval (DecidePrivilegedSession).
	status := domain.PrivilegedSessionStatusActive
	if params.HighImpact {
		status = domain.PrivilegedSessionStatusPendingApproval
	}

	const query = `
		INSERT INTO privileged_sessions (
			tenant_id, principal_id, requested_actions, ticket_ref, reason, status, duration_seconds, expires_at,
			requested_by, resource_scope, target_environment, high_impact,
			requester_assurance, requester_authn_at, requester_identity_session
		) VALUES (
			$1::uuid, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''), NULLIF($10, ''), NULLIF($11, ''), $12,
			$13, $14, $15
		) RETURNING ` + privilegedSessionColumns + `;`

	assurance, authnAt, idSession := stepUpColumns(params.StepUp)
	var ps *domain.PrivilegedSession
	err = s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		ps, scanErr = scanPrivilegedSession(tx.QueryRow(ctx, query,
			params.TenantID, params.PrincipalID, actions, params.TicketRef, params.Reason, status, durationSec, expiresAt,
			params.RequestedBy, params.ResourceScope, params.TargetEnvironment, params.HighImpact,
			assurance, authnAt, idSession,
		))
		return scanErr
	})
	if err != nil {
		s.log.Error("pg CreatePrivilegedSession failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return ps, nil
}

func (s *PgStore) FindPrivilegedSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.PrivilegedSession, error) {
	if sessionID == "" {
		return nil, domain.ErrPrivilegedSessionNotFound
	}

	const scopedQuery = `SELECT ` + privilegedSessionColumns + ` FROM privileged_sessions WHERE session_id = $1::uuid AND tenant_id = $2::uuid;`
	const unscopedQuery = `SELECT ` + privilegedSessionColumns + ` FROM privileged_sessions WHERE session_id = $1::uuid;`

	var ps *domain.PrivilegedSession
	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			var scanErr error
			ps, scanErr = scanPrivilegedSession(tx.QueryRow(ctx, scopedQuery, sessionID, tenantID))
			return scanErr
		})
	} else {
		err = s.withPlatformScope(ctx, func(tx pgx.Tx) error {
			var scanErr error
			ps, scanErr = scanPrivilegedSession(tx.QueryRow(ctx, unscopedQuery, sessionID))
			return scanErr
		})
	}

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || isUndefinedTable(err) {
			return nil, domain.ErrPrivilegedSessionNotFound
		}
		s.log.Error("pg FindPrivilegedSessionByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	// Dynamic expiry check: if active in DB but past expires_at, treat as EXPIRED
	if ps.Status == domain.PrivilegedSessionStatusActive && time.Now().UTC().After(ps.ExpiresAt) {
		ps.Status = domain.PrivilegedSessionStatusExpired
	}

	return ps, nil
}

func (s *PgStore) ListPrivilegedSessions(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.PrivilegedSession, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	query := `SELECT ` + privilegedSessionColumns + ` FROM privileged_sessions WHERE tenant_id = $1::uuid`
	args := []any{tenantID}

	if principalID != "" {
		args = append(args, principalID)
		query += fmt.Sprintf(" AND principal_id = $%d", len(args))
	}

	if activeOnly {
		query += " AND status = 'ACTIVE' AND expires_at > NOW()"
	}

	query += " ORDER BY created_at DESC;"

	var list []domain.PrivilegedSession
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, args...)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		for rows.Next() {
			ps, scanErr := scanPrivilegedSession(rows)
			if scanErr != nil {
				return scanErr
			}
			list = append(list, *ps)
		}
		return rows.Err()
	})
	if err != nil {
		if isUndefinedTable(err) {
			return []domain.PrivilegedSession{}, nil
		}
		s.log.Error("pg ListPrivilegedSessions failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if list == nil {
		list = []domain.PrivilegedSession{}
	}
	return list, nil
}

func (s *PgStore) RevokePrivilegedSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.PrivilegedSession, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if sessionID == "" {
		return nil, domain.ErrPrivilegedSessionNotFound
	}

	const query = `
		UPDATE privileged_sessions
		   SET status = 'REVOKED',
		       revoked_at = NOW(),
		       revoked_by = $3,
		       record_version = record_version + 1
		 WHERE session_id = $1::uuid
		   AND tenant_id = $2::uuid
		   AND status = 'ACTIVE'
		RETURNING ` + privilegedSessionColumns + `;`

	var ps *domain.PrivilegedSession
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		ps, scanErr = scanPrivilegedSession(tx.QueryRow(ctx, query, sessionID, tenantID, revokedBy))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			existing, findErr := s.FindPrivilegedSessionByID(ctx, sessionID, tenantID)
			if findErr != nil {
				return nil, findErr
			}
			if existing.Status != domain.PrivilegedSessionStatusActive {
				return nil, fmt.Errorf("%w: session status is %s", domain.ErrInvalidTransition, existing.Status)
			}
			return nil, domain.ErrPrivilegedSessionNotFound
		}
		s.log.Error("pg RevokePrivilegedSession failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return ps, nil
}

// DecidePrivilegedSession approves (ACTIVE, the clock starting now) or rejects
// a PENDING_APPROVAL JIT session. The approver's independence is the
// handler's check and a CHECK in 000030. ErrSessionNotPending when the
// session is not pending or its approval window has passed.
func (s *PgStore) DecidePrivilegedSession(ctx context.Context, sessionID, tenantID, approver string, approve bool, stepUp *domain.StepUpEvidence) (*domain.PrivilegedSession, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	const query = `
		UPDATE privileged_sessions
		   SET status      = CASE WHEN $4 THEN 'ACTIVE' ELSE 'REJECTED' END,
		       approved_by = $3,
		       approved_at = NOW(),
		       expires_at  = CASE WHEN $4 THEN NOW() + make_interval(secs => duration_seconds) ELSE expires_at END,
		       approver_assurance        = $6,
		       approver_authn_at         = $7,
		       approver_identity_session = $8
		 WHERE session_id = $1::uuid AND tenant_id = $2::uuid
		   AND status = 'PENDING_APPROVAL'
		   AND created_at > NOW() - make_interval(secs => $5)
		RETURNING ` + privilegedSessionColumns + `;`
	var ps *domain.PrivilegedSession
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		assurance, authnAt, idSession := stepUpColumns(stepUp)
		ps, scanErr = scanPrivilegedSession(tx.QueryRow(ctx, query, sessionID, tenantID, approver, approve,
			domain.PrivilegedSessionApprovalWindow.Seconds(), assurance, authnAt, idSession))
		return scanErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, findErr := s.FindPrivilegedSessionByID(ctx, sessionID, tenantID); findErr != nil {
			return nil, findErr
		}
		return nil, domain.ErrSessionNotPending
	}
	if err != nil {
		s.log.Error("pg DecidePrivilegedSession failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return ps, nil
}

// ReviewSession records the retrospective review of an ended JIT or
// break-glass session (§13/§14). kind is "privileged" or "break_glass".
// ErrSessionReviewNotPending when no review is pending on it.
func (s *PgStore) ReviewSession(ctx context.Context, kind, sessionID, tenantID, reviewer, outcome, notes string) error {
	if tenantID == "" {
		return domain.ErrTenantScopeRequired
	}
	table := "privileged_sessions"
	if kind == "break_glass" {
		table = "break_glass_sessions"
	}
	query := `UPDATE ` + table + `
		   SET review_status = $4, reviewed_by = $3, reviewed_at = NOW(), review_notes = NULLIF($5, '')
		 WHERE session_id = $1::uuid AND tenant_id = $2::uuid AND review_status = 'PENDING';`
	var affected int64
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, query, sessionID, tenantID, reviewer, outcome, notes)
		affected = tag.RowsAffected()
		return err
	})
	if err != nil {
		s.log.Error("pg ReviewSession failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if affected == 0 {
		return domain.ErrSessionReviewNotPending
	}
	return nil
}

// ── Break-Glass Emergency Sessions (ZS-IAM-001 §14 & §21) ───────────────────

const breakGlassSessionColumns = "session_id, tenant_id, principal_id, incident_id, reason, requested_actions, status, duration_seconds, expires_at, created_at, revoked_at, revoked_by, requested_by, review_status, reviewed_by, reviewed_at, review_notes, requester_assurance, requester_authn_at, requester_identity_session, " +
	"approvals_required, approved_by, approved_at, rejected_by, rejected_at, request_expires_at, " +
	"record_version"

func scanBreakGlassSession(row pgx.Row) (*domain.BreakGlassSession, error) {
	var bg domain.BreakGlassSession
	var tenantUUID, sessionUUID uuid.UUID
	var reqAssurance, reqSession *string
	var reqAuthnAt *time.Time
	var approvalsRequired int16
	err := row.Scan(
		&sessionUUID,
		&tenantUUID,
		&bg.PrincipalID,
		&bg.IncidentID,
		&bg.Reason,
		&bg.RequestedActions,
		&bg.Status,
		&bg.DurationSeconds,
		&bg.ExpiresAt,
		&bg.CreatedAt,
		&bg.RevokedAt,
		&bg.RevokedBy,
		&bg.RequestedBy,
		&bg.ReviewStatus,
		&bg.ReviewedBy,
		&bg.ReviewedAt,
		&bg.ReviewNotes,
		&reqAssurance, &reqAuthnAt, &reqSession,
		&approvalsRequired, &bg.ApprovedBy, &bg.ApprovedAt, &bg.RejectedBy, &bg.RejectedAt, &bg.RequestExpiresAt,
		&bg.RecordVersion,
	)
	if err != nil {
		return nil, err
	}
	bg.RequesterStepUp = stepUpEvidence(reqAssurance, reqAuthnAt, reqSession)
	bg.ApprovalsRequired = int(approvalsRequired)
	bg.Approvals = []domain.BreakGlassApproval{}
	bg.SessionID = sessionUUID.String()
	bg.TenantID = tenantUUID.String()
	return &bg, nil
}

func (s *PgStore) CreateBreakGlassSession(ctx context.Context, params domain.CreateBreakGlassSessionParams) (*domain.BreakGlassSession, error) {
	if params.TenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if params.PrincipalID == "" || params.Reason == "" {
		return nil, domain.ErrBreakGlassSessionIncomplete
	}
	// Scenario A16: Break-glass without declared incident is strictly prohibited
	if params.IncidentID == "" {
		return nil, domain.ErrBreakGlassIncidentRequired
	}

	durationSec, err := sessionDuration(params.DurationSeconds, 1800, params.MaxDurationSeconds, 7200)
	if err != nil {
		return nil, err
	}

	// AU-02: a REQUEST. It grants nothing until approvals_required independent
	// approvers approve it (ApproveBreakGlassSession), and its clock starts
	// then; expires_at is a placeholder until that moment. Unanswered, it
	// lapses at request_expires_at.
	now := time.Now().UTC()
	expiresAt := now.Add(time.Duration(durationSec) * time.Second)
	requestExpiresAt := now.Add(domain.BreakGlassApprovalWindow)
	quorum := params.ApprovalsRequired
	if quorum < 1 {
		quorum = 1
	}

	actions := params.RequestedActions
	if actions == nil {
		actions = []string{}
	}

	const query = `
		INSERT INTO break_glass_sessions (
			tenant_id, principal_id, incident_id, reason, requested_actions, status, duration_seconds, expires_at, requested_by,
			requester_assurance, requester_authn_at, requester_identity_session, approvals_required, request_expires_at
		) VALUES (
			$1::uuid, $2, $3, $4, $5, 'PENDING_APPROVAL', $6, $7, NULLIF($8, ''), $9, $10, $11, $12, $13
		) RETURNING ` + breakGlassSessionColumns + `;`

	assurance, authnAt, idSession := stepUpColumns(params.StepUp)
	var bg *domain.BreakGlassSession
	err = s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		bg, scanErr = scanBreakGlassSession(tx.QueryRow(ctx, query,
			params.TenantID, params.PrincipalID, params.IncidentID, params.Reason, actions, durationSec, expiresAt, params.RequestedBy,
			assurance, authnAt, idSession, quorum, requestExpiresAt,
		))
		return scanErr
	})
	if err != nil {
		s.log.Error("pg CreateBreakGlassSession failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return bg, nil
}

func (s *PgStore) FindBreakGlassSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.BreakGlassSession, error) {
	if sessionID == "" {
		return nil, domain.ErrBreakGlassSessionNotFound
	}

	const scopedQuery = `SELECT ` + breakGlassSessionColumns + ` FROM break_glass_sessions WHERE session_id = $1::uuid AND tenant_id = $2::uuid;`
	const unscopedQuery = `SELECT ` + breakGlassSessionColumns + ` FROM break_glass_sessions WHERE session_id = $1::uuid;`

	var bg *domain.BreakGlassSession
	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			var scanErr error
			if bg, scanErr = scanBreakGlassSession(tx.QueryRow(ctx, scopedQuery, sessionID, tenantID)); scanErr != nil {
				return scanErr
			}
			return attachBreakGlassApprovals(ctx, tx, []*domain.BreakGlassSession{bg})
		})
	} else {
		err = s.withPlatformScope(ctx, func(tx pgx.Tx) error {
			var scanErr error
			if bg, scanErr = scanBreakGlassSession(tx.QueryRow(ctx, unscopedQuery, sessionID)); scanErr != nil {
				return scanErr
			}
			return attachBreakGlassApprovals(ctx, tx, []*domain.BreakGlassSession{bg})
		})
	}

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || isUndefinedTable(err) {
			return nil, domain.ErrBreakGlassSessionNotFound
		}
		s.log.Error("pg FindBreakGlassSessionByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	// Scenario A17: dynamic expiry check
	if bg.Status == domain.BreakGlassSessionStatusActive && time.Now().UTC().After(bg.ExpiresAt) {
		bg.Status = domain.BreakGlassSessionStatusExpired
	}

	return bg, nil
}

func (s *PgStore) ListBreakGlassSessions(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.BreakGlassSession, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	query := `SELECT ` + breakGlassSessionColumns + ` FROM break_glass_sessions WHERE tenant_id = $1::uuid`
	args := []any{tenantID}

	if principalID != "" {
		args = append(args, principalID)
		query += fmt.Sprintf(" AND principal_id = $%d", len(args))
	}

	if activeOnly {
		query += " AND status = 'ACTIVE' AND expires_at > NOW()"
	}

	query += " ORDER BY created_at DESC;"

	var list []domain.BreakGlassSession
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, args...)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		var found []*domain.BreakGlassSession
		for rows.Next() {
			bg, scanErr := scanBreakGlassSession(rows)
			if scanErr != nil {
				return scanErr
			}
			found = append(found, bg)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if err := attachBreakGlassApprovals(ctx, tx, found); err != nil {
			return err
		}
		for _, bg := range found {
			list = append(list, *bg)
		}
		return nil
	})
	if err != nil {
		if isUndefinedTable(err) {
			return []domain.BreakGlassSession{}, nil
		}
		s.log.Error("pg ListBreakGlassSessions failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if list == nil {
		list = []domain.BreakGlassSession{}
	}
	return list, nil
}

func (s *PgStore) RevokeBreakGlassSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.BreakGlassSession, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if sessionID == "" {
		return nil, domain.ErrBreakGlassSessionNotFound
	}

	const query = `
		UPDATE break_glass_sessions
		   SET status = 'REVOKED',
		       revoked_at = NOW(),
		       revoked_by = $3,
		       record_version = record_version + 1
		 WHERE session_id = $1::uuid
		   AND tenant_id = $2::uuid
		   AND status = 'ACTIVE'
		RETURNING ` + breakGlassSessionColumns + `;`

	var bg *domain.BreakGlassSession
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		bg, scanErr = scanBreakGlassSession(tx.QueryRow(ctx, query, sessionID, tenantID, revokedBy))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			existing, findErr := s.FindBreakGlassSessionByID(ctx, sessionID, tenantID)
			if findErr != nil {
				return nil, findErr
			}
			if existing.Status != domain.BreakGlassSessionStatusActive {
				return nil, fmt.Errorf("%w: session status is %s", domain.ErrInvalidTransition, existing.Status)
			}
			return nil, domain.ErrBreakGlassSessionNotFound
		}
		s.log.Error("pg RevokeBreakGlassSession failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return bg, nil
}

// ── Tenant Support Sessions (ZS-IAM-001 §15 & §21) ──────────────────────────

const supportSessionColumns = "session_id, tenant_id, support_operator_id, ticket_ref, purpose, read_only, allow_bulk_export, allowed_actions, status, duration_seconds, expires_at, tenant_consent_obtained, created_at, revoked_at, revoked_by, requested_by, record_version, COALESCE(support_context_id, ''), COALESCE(subject_principal_id, '')"

func scanSupportSession(row pgx.Row) (*domain.SupportSession, error) {
	var ss domain.SupportSession
	var tenantUUID, sessionUUID uuid.UUID
	err := row.Scan(
		&sessionUUID,
		&tenantUUID,
		&ss.SupportOperatorID,
		&ss.TicketRef,
		&ss.Purpose,
		&ss.ReadOnly,
		&ss.AllowBulkExport,
		&ss.AllowedActions,
		&ss.Status,
		&ss.DurationSeconds,
		&ss.ExpiresAt,
		&ss.TenantConsentObtained,
		&ss.CreatedAt,
		&ss.RevokedAt,
		&ss.RevokedBy,
		&ss.RequestedBy,
		&ss.RecordVersion,
		&ss.SupportContextID,
		&ss.SubjectPrincipalID,
	)
	if err != nil {
		return nil, err
	}
	ss.SessionID = sessionUUID.String()
	ss.TenantID = tenantUUID.String()
	return &ss, nil
}

func (s *PgStore) CreateSupportSession(ctx context.Context, params domain.CreateSupportSessionParams) (*domain.SupportSession, error) {
	if params.TenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if params.SupportOperatorID == "" || params.TicketRef == "" || params.Purpose == "" {
		return nil, domain.ErrSupportSessionIncomplete
	}

	durationSec, err := sessionDuration(params.DurationSeconds, 3600, params.MaxDurationSeconds, 86400)
	if err != nil {
		return nil, err
	}

	expiresAt := time.Now().UTC().Add(time.Duration(durationSec) * time.Second)

	actions := params.AllowedActions
	if actions == nil {
		actions = []string{}
	}

	const query = `
		INSERT INTO support_sessions (
			tenant_id, support_operator_id, ticket_ref, purpose, read_only, allow_bulk_export,
			allowed_actions, status, duration_seconds, expires_at, tenant_consent_obtained, requested_by
		) VALUES (
			$1::uuid, $2, $3, $4, $5, $6, $7, 'ACTIVE', $8, $9, $10, NULLIF($11, '')
		) RETURNING ` + supportSessionColumns + `;`

	var ss *domain.SupportSession
	err = s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		ss, scanErr = scanSupportSession(tx.QueryRow(ctx, query,
			params.TenantID, params.SupportOperatorID, params.TicketRef, params.Purpose,
			params.ReadOnly, params.AllowBulkExport, actions, durationSec, expiresAt, params.TenantConsentObtained, params.RequestedBy,
		))
		return scanErr
	})
	if err != nil {
		s.log.Error("pg CreateSupportSession failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return ss, nil
}

// CreateSupportSessionFromGrant makes the support session an approved
// identity support grant stands for (000049). Idempotent on the grant: when a
// session for it exists already, that session is returned with created=false.
// Reads are allowed; the only writes are p.AllowedActions. The support layer
// refuses every write in a read_only session, named or not, so a session with
// allowed writes is stored read_only=false: "writes only when named".
func (s *PgStore) CreateSupportSessionFromGrant(ctx context.Context, p domain.GrantSupportSessionParams) (*domain.SupportSession, bool, error) {
	if p.TenantID == "" {
		return nil, false, domain.ErrTenantScopeRequired
	}
	if p.SupportContextID == "" || p.SupportOperatorID == "" || p.TicketRef == "" || p.Purpose == "" {
		return nil, false, domain.ErrSupportSessionIncomplete
	}
	actions := p.AllowedActions
	if actions == nil {
		actions = []string{}
	}
	duration := int(time.Until(p.ExpiresAt) / time.Second)
	if duration < 1 {
		duration = 1
	}
	const insert = `
		INSERT INTO support_sessions (
			tenant_id, support_operator_id, ticket_ref, purpose, read_only, allow_bulk_export,
			allowed_actions, status, duration_seconds, expires_at, tenant_consent_obtained, requested_by,
			support_context_id, subject_principal_id
		) VALUES (
			$1::uuid, $2, $3, $4, cardinality($5::text[]) = 0, false, $5, 'ACTIVE', $6, $7, true, NULLIF($8, ''), $9, NULLIF($10, '')
		)
		ON CONFLICT (tenant_id, support_context_id) WHERE support_context_id IS NOT NULL DO NOTHING
		RETURNING ` + supportSessionColumns + `;`
	const existing = `SELECT ` + supportSessionColumns + ` FROM support_sessions WHERE tenant_id = $1::uuid AND support_context_id = $2;`

	var ss *domain.SupportSession
	created := true
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		ss, scanErr = scanSupportSession(tx.QueryRow(ctx, insert, p.TenantID, p.SupportOperatorID, p.TicketRef, p.Purpose,
			actions, duration, p.ExpiresAt, p.RequestedBy, p.SupportContextID, p.SubjectPrincipalID))
		if errors.Is(scanErr, pgx.ErrNoRows) {
			created = false
			ss, scanErr = scanSupportSession(tx.QueryRow(ctx, existing, p.TenantID, p.SupportContextID))
		}
		return scanErr
	})
	if err != nil {
		s.log.Error("pg CreateSupportSessionFromGrant failed", zap.Error(err))
		return nil, false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return ss, created, nil
}

// FindSupportSessionByContextID reads the session made from an identity
// support grant. Expiry is applied as FindSupportSessionByID applies it.
func (s *PgStore) FindSupportSessionByContextID(ctx context.Context, supportContextID, tenantID string) (*domain.SupportSession, error) {
	if supportContextID == "" || tenantID == "" {
		return nil, domain.ErrSupportSessionNotFound
	}
	const q = `SELECT ` + supportSessionColumns + ` FROM support_sessions WHERE tenant_id = $1::uuid AND support_context_id = $2;`
	var ss *domain.SupportSession
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		ss, scanErr = scanSupportSession(tx.QueryRow(ctx, q, tenantID, supportContextID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || isUndefinedTable(err) {
			return nil, domain.ErrSupportSessionNotFound
		}
		s.log.Error("pg FindSupportSessionByContextID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if ss.Status == domain.SupportSessionStatusActive && time.Now().UTC().After(ss.ExpiresAt) {
		ss.Status = domain.SupportSessionStatusExpired
	}
	return ss, nil
}

// RevokeSupportSessionByContext revokes the ACTIVE session made from an
// identity support grant. Reports whether one changed: a revocation for a
// grant with no live session (already revoked, or never projected) is a no-op.
func (s *PgStore) RevokeSupportSessionByContext(ctx context.Context, tenantID, supportContextID, revokedBy string) (bool, error) {
	if tenantID == "" || supportContextID == "" {
		return false, domain.ErrTenantScopeRequired
	}
	var changed bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE support_sessions
			   SET status = 'REVOKED', revoked_at = NOW(), revoked_by = NULLIF($3, ''),
			       record_version = record_version + 1
			 WHERE tenant_id = $1::uuid AND support_context_id = $2 AND status = 'ACTIVE'`,
			tenantID, supportContextID, revokedBy)
		changed = err == nil && tag.RowsAffected() > 0
		return err
	})
	if err != nil {
		s.log.Error("pg RevokeSupportSessionByContext failed", zap.Error(err))
		return false, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return changed, nil
}

func (s *PgStore) FindSupportSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.SupportSession, error) {
	if sessionID == "" {
		return nil, domain.ErrSupportSessionNotFound
	}

	const scopedQuery = `SELECT ` + supportSessionColumns + ` FROM support_sessions WHERE session_id = $1::uuid AND tenant_id = $2::uuid;`
	const unscopedQuery = `SELECT ` + supportSessionColumns + ` FROM support_sessions WHERE session_id = $1::uuid;`

	var ss *domain.SupportSession
	var err error
	if tenantID != "" {
		err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			var scanErr error
			ss, scanErr = scanSupportSession(tx.QueryRow(ctx, scopedQuery, sessionID, tenantID))
			return scanErr
		})
	} else {
		err = s.withPlatformScope(ctx, func(tx pgx.Tx) error {
			var scanErr error
			ss, scanErr = scanSupportSession(tx.QueryRow(ctx, unscopedQuery, sessionID))
			return scanErr
		})
	}

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || isUndefinedTable(err) {
			return nil, domain.ErrSupportSessionNotFound
		}
		s.log.Error("pg FindSupportSessionByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}

	// Dynamic expiry check
	if ss.Status == domain.SupportSessionStatusActive && time.Now().UTC().After(ss.ExpiresAt) {
		ss.Status = domain.SupportSessionStatusExpired
	}

	return ss, nil
}

func (s *PgStore) ListSupportSessions(ctx context.Context, tenantID string, activeOnly bool) ([]domain.SupportSession, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	query := `SELECT ` + supportSessionColumns + ` FROM support_sessions WHERE tenant_id = $1::uuid`
	args := []any{tenantID}

	if activeOnly {
		query += " AND status = 'ACTIVE' AND expires_at > NOW()"
	}

	query += " ORDER BY created_at DESC;"

	var list []domain.SupportSession
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, args...)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		for rows.Next() {
			ss, scanErr := scanSupportSession(rows)
			if scanErr != nil {
				return scanErr
			}
			list = append(list, *ss)
		}
		return rows.Err()
	})
	if err != nil {
		if isUndefinedTable(err) {
			return []domain.SupportSession{}, nil
		}
		s.log.Error("pg ListSupportSessions failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if list == nil {
		list = []domain.SupportSession{}
	}
	return list, nil
}

func (s *PgStore) RevokeSupportSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.SupportSession, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if sessionID == "" {
		return nil, domain.ErrSupportSessionNotFound
	}

	const query = `
		UPDATE support_sessions
		   SET status = 'REVOKED',
		       revoked_at = NOW(),
		       revoked_by = $3,
		       record_version = record_version + 1
		 WHERE session_id = $1::uuid
		   AND tenant_id = $2::uuid
		   AND status = 'ACTIVE'
		RETURNING ` + supportSessionColumns + `;`

	var ss *domain.SupportSession
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		ss, scanErr = scanSupportSession(tx.QueryRow(ctx, query, sessionID, tenantID, revokedBy))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			existing, findErr := s.FindSupportSessionByID(ctx, sessionID, tenantID)
			if findErr != nil {
				return nil, findErr
			}
			if existing.Status != domain.SupportSessionStatusActive {
				return nil, fmt.Errorf("%w: session status is %s", domain.ErrInvalidTransition, existing.Status)
			}
			return nil, domain.ErrSupportSessionNotFound
		}
		s.log.Error("pg RevokeSupportSession failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return ss, nil
}

// ── authority_limits (ZS-IAM-001 §12, §21, §22) ──────────────────────────

const authorityLimitColumns = `authority_limit_id, tenant_id, principal_id, role_id, authority_type, legal_entity_id, book_id, org_unit_id, COALESCE(currency, ''), lower_limit::text, upper_limit::text, effective_from, effective_to, created_at,
	status, pending_action, supersedes_id::text, requested_by, requested_at, request_reason, decided_by, decided_at, last_decision, version, limit_kind`

func scanAuthorityLimit(row pgx.Row) (*domain.AuthorityLimit, error) {
	al := &domain.AuthorityLimit{}
	err := row.Scan(&al.AuthorityLimitID, &al.TenantID, &al.PrincipalID, &al.RoleID,
		&al.AuthorityType, &al.LegalEntityID, &al.BookID, &al.OrgUnitID,
		&al.Currency, &al.LowerLimit, &al.UpperLimit,
		&al.EffectiveFrom, &al.EffectiveTo, &al.CreatedAt,
		&al.Status, &al.PendingAction, &al.SupersedesID, &al.RequestedBy, &al.RequestedAt, &al.RequestReason,
		&al.DecidedBy, &al.DecidedAt, &al.LastDecision, &al.Version, &al.LimitKind)
	return al, err
}

func (s *PgStore) CreateAuthorityLimit(ctx context.Context, params domain.CreateAuthorityLimitParams) (*domain.AuthorityLimit, error) {
	if params.TenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	if params.PrincipalID == nil && params.RoleID == nil {
		return nil, domain.ErrAuthorityLimitTargetRequired
	}
	if params.AuthorityLimitID == "" {
		params.AuthorityLimitID = uuid.New().String()
	}
	if params.LimitKind == "" {
		params.LimitKind = domain.AuthorityLimitMonetary
	}
	// A count has no currency (000040 refuses one on a QUANTITY limit).
	if params.Currency == "" && params.LimitKind == domain.AuthorityLimitMonetary {
		params.Currency = "GBP"
	}
	if params.LowerLimit == "" {
		params.LowerLimit = "0"
	}
	if params.EffectiveFrom.IsZero() {
		params.EffectiveFrom = time.Now().UTC()
	}

	// A REQUEST (000035, AU-03): PENDING_APPROVAL, limiting nothing until an
	// independent holder of iam.authority_limit.approve approves it. With a
	// supersedes_id it is a CHANGE to that limit, which stays in force until
	// then (the partial unique index allows one open change per limit).
	const query = `
		INSERT INTO authority_limits (
			authority_limit_id, tenant_id, principal_id, role_id,
			authority_type, legal_entity_id, book_id, org_unit_id,
			currency, lower_limit, upper_limit, effective_from, effective_to,
			status, requested_by, requested_at, request_reason, supersedes_id, limit_kind
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''), $10::numeric, $11::numeric, $12, $13,
			'PENDING_APPROVAL', NULLIF($14, ''), NOW(), NULLIF($15, ''), NULLIF($16, '')::uuid, $17)
		RETURNING ` + authorityLimitColumns + `;`

	var al *domain.AuthorityLimit
	err := s.withRLS(ctx, params.TenantID, func(tx pgx.Tx) error {
		var scanErr error
		al, scanErr = scanAuthorityLimit(tx.QueryRow(ctx, query,
			params.AuthorityLimitID, params.TenantID, params.PrincipalID, params.RoleID,
			params.AuthorityType, params.LegalEntityID, params.BookID, params.OrgUnitID,
			params.Currency, params.LowerLimit, params.UpperLimit, params.EffectiveFrom, params.EffectiveTo,
			params.RequestedBy, params.RequestReason, params.SupersedesID, params.LimitKind))
		return scanErr
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch pgErr.Code {
			case "23505": // uq_authority_limits_one_pending_change
				return nil, domain.ErrChangePending
			case "23514", "22P02", "22003": // bounds CHECK, unparseable or out-of-range amount
				return nil, fmt.Errorf("%w: %s", domain.ErrAuthorityLimitInvalid, pgErr.Message)
			}
		}
		s.log.Error("pg CreateAuthorityLimit failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return al, nil
}

func (s *PgStore) FindAuthorityLimitByID(ctx context.Context, limitID, tenantID string) (*domain.AuthorityLimit, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}
	const query = `SELECT ` + authorityLimitColumns + ` FROM authority_limits WHERE authority_limit_id = $1::uuid AND tenant_id = $2::uuid;`

	var al *domain.AuthorityLimit
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var scanErr error
		al, scanErr = scanAuthorityLimit(tx.QueryRow(ctx, query, limitID, tenantID))
		return scanErr
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrAuthorityLimitNotFound
		}
		s.log.Error("pg FindAuthorityLimitByID failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return al, nil
}

func (s *PgStore) ListAuthorityLimits(ctx context.Context, tenantID string, principalID, roleID, authorityType string) ([]domain.AuthorityLimit, error) {
	if tenantID == "" {
		return nil, domain.ErrTenantScopeRequired
	}

	const query = `
		SELECT ` + authorityLimitColumns + `
		  FROM authority_limits
		 WHERE tenant_id = $1::uuid
		   AND ($2 = '' OR principal_id = $2)
		   AND ($3 = '' OR role_id::text = $3)
		   AND ($4 = '' OR authority_type = $4)
		 ORDER BY created_at DESC;`

	var list []domain.AuthorityLimit
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, query, tenantID, principalID, roleID, authorityType)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		for rows.Next() {
			al, scanErr := scanAuthorityLimit(rows)
			if scanErr != nil {
				return scanErr
			}
			list = append(list, *al)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListAuthorityLimits failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if list == nil {
		list = []domain.AuthorityLimit{}
	}
	return list, nil
}

// ── Phase 5: Workload Identity & Access Reviews ──────────────────────────────

func (s *PgStore) FindWorkloadBinding(ctx context.Context, workloadID, tenantID string) (*domain.WorkloadBinding, error) {
	const query = `
		SELECT workload_id, tenant_id, allowed_audience, allowed_actions, active_flag, created_at
		FROM workload_bindings
		WHERE workload_id = $1
		  AND (tenant_id = NULLIF($2, '')::uuid OR tenant_id IS NULL)
		  AND active_flag = TRUE
		LIMIT 1;`

	var wb domain.WorkloadBinding
	var tid uuid.UUID
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, query, workloadID, tenantID)
		return row.Scan(&wb.WorkloadID, &tid, &wb.AllowedAudience, &wb.AllowedActions, &wb.ActiveFlag, &wb.CreatedAt)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || isUndefinedTable(err) {
			return nil, domain.ErrWorkloadBindingNotFound
		}
		s.log.Error("pg FindWorkloadBinding failed", zap.String("workload_id", workloadID), zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	wb.TenantID = tid.String()
	return &wb, nil
}

func (s *PgStore) CreateWorkloadBinding(ctx context.Context, wb domain.WorkloadBinding) (*domain.WorkloadBinding, error) {
	const query = `
		INSERT INTO workload_bindings (workload_id, tenant_id, allowed_audience, allowed_actions, active_flag, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (workload_id, tenant_id) DO UPDATE
		SET allowed_audience = EXCLUDED.allowed_audience,
		    allowed_actions = EXCLUDED.allowed_actions,
		    active_flag = EXCLUDED.active_flag;`

	tUUID, err := uuid.Parse(wb.TenantID)
	if err != nil {
		return nil, fmt.Errorf("invalid tenant_id: %w", err)
	}

	createdAt := wb.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	err = s.withRLS(ctx, wb.TenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query, wb.WorkloadID, tUUID, wb.AllowedAudience, wb.AllowedActions, wb.ActiveFlag, createdAt)
		return err
	})
	if err != nil {
		s.log.Error("pg CreateWorkloadBinding failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return &wb, nil
}

// sessionDuration resolves a requested session length: requested when
// positive, else def; refused with ErrSessionDurationExceeded above max (or
// above ceiling when no max is configured). It never shortens a request
// (Governance audit register B-01): a person asking for more than the maximum
// and silently receiving less believes they hold access they do not. A
// default above a configured maximum is capped to it, since no one asked for
// that length.
func sessionDuration(requested, def, max, ceiling int) (int, error) {
	if max <= 0 {
		max = ceiling
	}
	if requested <= 0 {
		if def > max {
			return max, nil
		}
		return def, nil
	}
	if requested > max {
		return 0, fmt.Errorf("%w: %d seconds requested, maximum %d", domain.ErrSessionDurationExceeded, requested, max)
	}
	return requested, nil
}

// stepUpColumns flattens step-up evidence into its three nullable columns.
func stepUpColumns(e *domain.StepUpEvidence) (assurance *string, authnAt *time.Time, session *string) {
	if e == nil || e.Assurance == "" || e.AuthnAt.IsZero() {
		return nil, nil, nil
	}
	a, t := e.Assurance, e.AuthnAt.UTC()
	assurance, authnAt = &a, &t
	if e.SessionContextID != "" {
		sid := e.SessionContextID
		session = &sid
	}
	return assurance, authnAt, session
}

// stepUpEvidence rebuilds step-up evidence from its columns; nil when none was
// recorded (a row from before 000033).
func stepUpEvidence(assurance *string, authnAt *time.Time, session *string) *domain.StepUpEvidence {
	if assurance == nil || authnAt == nil {
		return nil
	}
	e := &domain.StepUpEvidence{Assurance: *assurance, AuthnAt: authnAt.UTC()}
	if session != nil {
		e.SessionContextID = *session
	}
	return e
}
