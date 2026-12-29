// Package cache puts a short-lived, self-invalidating read cache in front of
// the authorization store's evaluation queries.
//
// ── WHY ──────────────────────────────────────────────────────────────────────
//
// POST /v1/authorize is called on nearly every mutating request across ~60
// services and, before this, it went to the database every time — five
// separate transactions per evaluation on the worst path (grants, delegations,
// static SoD, own-object SoD, then the decision-log insert), with the
// delegation lookup itself running one more transaction per delegator. A
// single authorize call was measured at 1.07s. Nothing on the platform's
// hottest path was cached at all.
//
// ── WHAT IS AND IS NOT CACHED ────────────────────────────────────────────────
//
// Cached: the four evaluation READS — FindGrantedActions, FindDelegatedActions,
// CheckSoDConflict, CheckOwnObjectSoD — plus FindABACRules. All are pure
// functions of (their arguments, the current state of the tables they read).
//
// NOT cached, and this is the important half:
//
//	RecordAccessDecision   Every evaluation writes its own decision artifact.
//	                       The critical constraint is that no material action
//	                       executes without one, so this insert happens on
//	                       every call, cache hit or not. A cached decision id
//	                       returned twice would be a request with no evidence.
//	the DECISION itself    Only the inputs are cached. The layers still run,
//	                       the outcome is still computed, the event is still
//	                       published, the SIEM signal is still streamed.
//
// So a cache hit removes database round-trips, never an obligation.
//
// ── STALENESS, STATED PLAINLY ────────────────────────────────────────────────
//
// This is an in-process cache, so each replica has its own. A write through
// THIS process invalidates immediately and exactly (see the generation
// counters below); a write through ANOTHER replica, or directly against the
// database, is not seen until the entry expires.
//
// That makes the TTL the real bound on how long a revoked grant can still
// authorize, and it is why the default is deliberately small — 5 seconds — and
// why AUTHZ_CACHE_TTL_SECONDS=0 disables the cache entirely rather than merely
// shortening it. A deployment that cannot accept a 5-second window on
// revocation should set 0 and pay the round-trips; a deployment that wants
// more speed should raise it knowingly, with that sentence in mind.
//
// Revocation of a SESSION, as opposed to a grant, does not depend on this at
// all — identity-context-svc evicts sessions on the authority.revoked event.
package cache

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"zoiko.io/authorization-svc/internal/domain"
)

// Inner is the store shape the cache wraps. It is the full set of methods the
// handler needs, because the decorator has to satisfy the same interface —
// most are pass-throughs, and the ones that are not are grouped below.
type Inner interface {
	CreateRole(ctx context.Context, params domain.CreateRoleParams) (*domain.Role, bool, error)
	SetRoleActive(ctx context.Context, roleID, tenantID string, active bool, expectedVersion int64) (*domain.Role, error)
	FindRoleByID(ctx context.Context, roleID string) (*domain.Role, error)
	CreatePermissionBundle(ctx context.Context, params domain.CreatePermissionBundleParams) (*domain.PermissionBundle, bool, error)
	ListPermissionBundles(ctx context.Context, roleID, tenantID string) ([]domain.PermissionBundle, error)
	SetPermissionBundleActive(ctx context.Context, permissionBundleID, tenantID string, active bool, expectedVersion int64) (*domain.PermissionBundle, error)
	CreateRoleAssignment(ctx context.Context, params domain.CreateRoleAssignmentParams) (*domain.PrincipalRoleAssignment, error)
	RevokeRoleAssignment(ctx context.Context, assignmentID, tenantID string) (*domain.PrincipalRoleAssignment, error)
	ListRoleAssignments(ctx context.Context, tenantID, principalID, roleID string, activeOnly bool) ([]domain.PrincipalRoleAssignment, error)
	ListRoles(ctx context.Context, tenantID string, activeOnly bool) ([]domain.Role, error)
	ListDelegatedAuthorities(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.DelegatedAuthority, error)
	CreateDelegatedAuthority(ctx context.Context, params domain.CreateDelegatedAuthorityParams) (*domain.DelegatedAuthority, error)
	FindDelegatedAuthorityByID(ctx context.Context, delegatedAuthorityID, tenantID string) (*domain.DelegatedAuthority, error)
	RevokeDelegatedAuthority(ctx context.Context, delegatedAuthorityID, tenantID string) (*domain.DelegatedAuthority, error)
	ProjectDelegation(ctx context.Context, params domain.ProjectDelegationParams) (*domain.DelegatedAuthority, error)
	RevokeProjectedDelegation(ctx context.Context, sourceService, sourceDelegationID, tenantID string, version int64) (*domain.DelegatedAuthority, error)
	FindDelegationCeilings(ctx context.Context, principalID, legalEntityID, tenantID, actionType string) ([]domain.DelegationCeiling, error)
	FindEntityStatus(ctx context.Context, legalEntityID, tenantID string) (string, error)
	FindEntityTenant(ctx context.Context, legalEntityID string) (string, error)
	FindPrincipalTenants(ctx context.Context, principalID string) ([]string, error)
	ProjectEntityStatus(ctx context.Context, params domain.ProjectEntityStatusParams) error
	CreateSoDRule(ctx context.Context, params domain.CreateSoDRuleParams) (*domain.SoDRule, error)
	ListSoDRules(ctx context.Context, tenantID string) ([]domain.SoDRule, error)
	SetSoDRuleActive(ctx context.Context, sodRuleID, tenantID string, active bool, expectedVersion int64) (*domain.SoDRule, error)
	CreateABACRule(ctx context.Context, params domain.CreateABACRuleParams) (*domain.ABACRule, error)
	SetABACRuleActive(ctx context.Context, abacRuleID, tenantID string, active bool, expectedVersion int64) (*domain.ABACRule, error)
	ListABACRules(ctx context.Context, tenantID, actionType string) ([]domain.ABACRule, error)
	FindABACRules(ctx context.Context, actionType, tenantID string) ([]domain.ABACRule, error)
	FindGrantedActions(ctx context.Context, principalID, legalEntityID, tenantID string) ([]string, string, error)
	FindGrantedActionsScoped(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID string) ([]string, string, error)
	FindDelegatedActions(ctx context.Context, principalID, legalEntityID, tenantID string) ([]string, string, error)
	FindDelegatedActionsScoped(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID string) ([]string, string, error)
	CreateAuthorityLimit(ctx context.Context, params domain.CreateAuthorityLimitParams) (*domain.AuthorityLimit, error)
	FindAuthorityLimitByID(ctx context.Context, limitID, tenantID string) (*domain.AuthorityLimit, error)
	ListAuthorityLimits(ctx context.Context, tenantID string, principalID, roleID, authorityType string) ([]domain.AuthorityLimit, error)
	CheckSoDConflict(ctx context.Context, grantedActions []string, candidateAction, tenantID string) (string, bool, error)
	CheckOwnObjectSoD(ctx context.Context, actionType, tenantID string) (bool, error)
	RecordAccessDecision(ctx context.Context, params domain.RecordAccessDecisionParams) (*domain.AccessDecisionLog, error)
	FindAccessDecisionByID(ctx context.Context, accessDecisionID, tenantID string) (*domain.AccessDecisionLog, error)
	ListAccessDecisions(ctx context.Context, tenantID string, params domain.ListAccessDecisionsParams) (*domain.AccessDecisionPage, error)
	ProjectPrincipalStatus(ctx context.Context, params domain.ProjectPrincipalStatusParams) (*domain.PrincipalStatusProjection, error)
	FindPrincipalStatus(ctx context.Context, principalID, tenantID string) (string, error)

	// Privileged Access Management (JIT Elevation - ZS-IAM-001 §13 & §21).
	CreatePrivilegedSession(ctx context.Context, params domain.CreatePrivilegedSessionParams) (*domain.PrivilegedSession, error)
	FindPrivilegedSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.PrivilegedSession, error)
	ListPrivilegedSessions(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.PrivilegedSession, error)
	RevokePrivilegedSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.PrivilegedSession, error)
	DecidePrivilegedSession(ctx context.Context, sessionID, tenantID, approver string, approve bool, stepUp *domain.StepUpEvidence) (*domain.PrivilegedSession, error)
	ReviewSession(ctx context.Context, kind, sessionID, tenantID, reviewer, outcome, notes string) error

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

	// Workload Identity (ZS-IAM-001 §16)
	FindWorkloadBinding(ctx context.Context, workloadID, tenantID string) (*domain.WorkloadBinding, error)
	CreateWorkloadBinding(ctx context.Context, binding domain.WorkloadBinding) (*domain.WorkloadBinding, error)

	// Access Reviews & Continuous Access Certification (ZS-IAM-001 §21, §24)
}

// The cache namespaces. A write invalidates whole namespaces for a tenant
// rather than computing which individual keys it affected: working out that a
// new permission bundle changes the grant set of every principal holding any
// assignment to that role means running the very queries the cache exists to
// avoid. Namespace granularity is coarse, correct, and cheap.
const (
	nsGrants     = "grants"
	nsDelegation = "delegation"
	nsSoD        = "sod"
	nsABAC       = "abac"

	// nsPrincipal caches the layer-0 principal-status read. Its own namespace
	// rather than nsGrants: a status change invalidates one principal's
	// standing and nothing about what any role grants, and folding it into
	// nsGrants would make every suspension throw away the whole tenant's
	// cached grant sets — on the platform's hottest path, for a change that
	// affects one principal.
	nsPrincipal = "principal"
)

// DefaultTTL is the staleness bound when none is configured. Small on
// purpose — see the package comment on what the TTL actually bounds.
const DefaultTTL = 5 * time.Second

// maxEntries bounds the map. The key space is (principal × entity × tenant),
// which on this platform is large and mostly cold, so an unbounded map here
// would be the memory leak version of the problem partitioning solved for
// access_decision_log. On overflow, expired entries are dropped first and the
// whole map only if that was not enough — a cleared cache costs latency, a
// growing one costs the process.
const maxEntries = 50_000

type entry struct {
	value     any
	expiresAt time.Time
}

// Store decorates Inner with a TTL cache on the evaluation reads and
// invalidates the affected namespace on every write it passes through.
type Store struct {
	inner Inner
	ttl   time.Duration
	log   *zap.Logger

	// entityTenants: legal entity -> owning tenant, positive answers only
	// (see FindEntityTenant).
	entityTenants sync.Map

	mu      sync.Mutex
	entries map[string]entry

	// gen is the generation counter per (namespace, tenant). It is part of
	// every cache key, so bumping it makes every existing entry for that
	// namespace and tenant unreachable in O(1) without walking the map. The
	// orphaned entries are reclaimed by the overflow sweep.
	//
	// A write with no tenant, and a write to a PLATFORM-WIDE rule (SoD or
	// ABAC with tenant_id NULL), bump the namespace's global counter instead,
	// which is also in every key — a platform-wide rule binds every tenant,
	// so invalidating only the author's scope would leave every other
	// tenant's cached decisions unaware of a control that now applies to them.
	gen       map[string]uint64
	globalGen map[string]uint64

	// watermark is the data's own "policy_version|assignment_version"
	// (migration 000028), refreshed by RunWatermark and part of every key.
	// The generation counters above only see writes through THIS process;
	// the watermark sees every write, on any replica or straight to the
	// database, within one refresh (ZS-IAM-001 §19 "assignment version,
	// policy version" in the key). watermarkMode is set once RunWatermark
	// starts; from then on a watermark older than watermarkMaxAge bypasses
	// the cache, so an unreadable watermark costs round-trips, never
	// freshness.
	watermarkMode   bool
	watermark       string
	watermarkAt     time.Time
	watermarkMaxAge time.Duration

	hits          uint64
	misses        uint64
	invalidations uint64
}

// New wraps inner. A ttl of zero or less disables caching completely: every
// read goes through, and the write paths still invalidate (harmlessly), so
// AUTHZ_CACHE_TTL_SECONDS=0 is a true off switch rather than a 0-second TTL that
// still allocates.
func New(inner Inner, ttl time.Duration, log *zap.Logger) *Store {
	return &Store{
		inner:     inner,
		ttl:       ttl,
		log:       log,
		entries:   make(map[string]entry),
		gen:       make(map[string]uint64),
		globalGen: make(map[string]uint64),
	}
}

// Enabled reports whether reads are actually cached.
func (s *Store) Enabled() bool { return s.ttl > 0 }

// Stats returns cumulative hit/miss counts and the current entry count, for
// the /metrics surface and for tests that need to prove a hit was a hit
// rather than a fast miss.
func (s *Store) Stats() (hits, misses uint64, entries int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits, s.misses, len(s.entries)
}

// Telemetry is Stats plus the invalidation count and the watermark's age, for
// the §26 cache-health families (telemetry.CacheStats). watermarkOK is false
// until a watermark source has been read at least once.
func (s *Store) Telemetry() (hits, misses, invalidations uint64, entries int, watermarkAge time.Duration, watermarkOK bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watermarkMode && !s.watermarkAt.IsZero() {
		watermarkAge, watermarkOK = time.Since(s.watermarkAt), true
	}
	return s.hits, s.misses, s.invalidations, len(s.entries), watermarkAge, watermarkOK
}

func (s *Store) key(ns, tenantID string, parts ...string) string {
	s.mu.Lock()
	g := s.gen[ns+"|"+tenantID]
	gg := s.globalGen[ns]
	wm := s.watermark
	s.mu.Unlock()

	var b strings.Builder
	b.WriteString(ns)
	b.WriteByte('|')
	b.WriteString(tenantID)
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(g, 10))
	b.WriteByte('|')
	b.WriteString(strconv.FormatUint(gg, 10))
	b.WriteByte('|')
	b.WriteString(wm)
	for _, p := range parts {
		b.WriteByte('|')
		b.WriteString(p)
	}
	return b.String()
}

func (s *Store) load(key string) (any, bool) {
	if !s.Enabled() {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.watermarkFreshLocked() {
		s.misses++
		return nil, false
	}
	e, ok := s.entries[key]
	if !ok || time.Now().After(e.expiresAt) {
		s.misses++
		return nil, false
	}
	s.hits++
	return e.value, true
}

func (s *Store) save(key string, value any) {
	if !s.Enabled() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.watermarkFreshLocked() {
		return
	}
	if len(s.entries) >= maxEntries {
		s.sweepLocked()
	}
	s.entries[key] = entry{value: value, expiresAt: time.Now().Add(s.ttl)}
}

// watermarkFreshLocked reports whether cached entries may be used. Without a
// watermark source (tests, AUTHZ_CACHE_TTL_SECONDS with no refresher) the
// generation counters and the TTL are the only bounds, as before. With one,
// the cache is used only while the watermark is recent. Caller holds s.mu.
func (s *Store) watermarkFreshLocked() bool {
	if !s.watermarkMode {
		return true
	}
	return !s.watermarkAt.IsZero() && time.Since(s.watermarkAt) <= s.watermarkMaxAge
}

// SetWatermark records a watermark read. Exported for RunWatermark and tests.
func (s *Store) SetWatermark(policy, assignment int64, at time.Time) {
	wm := strconv.FormatInt(policy, 10) + "." + strconv.FormatInt(assignment, 10)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.watermarkMode = true
	if s.watermarkMaxAge <= 0 {
		s.watermarkMaxAge = 3 * time.Second
	}
	s.watermark, s.watermarkAt = wm, at
}

// RunWatermark refreshes the version watermark every interval until ctx ends.
// read is the store's VersionWatermark. A failed read is logged and leaves
// the old watermark ageing out, after which reads bypass the cache.
func (s *Store) RunWatermark(ctx context.Context, read func(context.Context) (int64, int64, error), every time.Duration) {
	if every <= 0 {
		every = time.Second
	}
	s.mu.Lock()
	s.watermarkMode, s.watermarkMaxAge = true, 3*every
	s.mu.Unlock()
	tick := time.NewTicker(every)
	defer tick.Stop()
	failing := false
	for {
		p, a, err := read(ctx)
		switch {
		case err == nil:
			s.SetWatermark(p, a, time.Now())
			if failing {
				s.log.Info("authorization cache watermark readable again")
				failing = false
			}
		case ctx.Err() == nil && !failing:
			s.log.Warn("authorization cache watermark unreadable — the cache is bypassed until it is", zap.Error(err))
			failing = true
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// sweepLocked drops expired entries, and everything if that was not enough.
// Caller holds s.mu.
func (s *Store) sweepLocked() {
	now := time.Now()
	for k, e := range s.entries {
		if now.After(e.expiresAt) {
			delete(s.entries, k)
		}
	}
	if len(s.entries) >= maxEntries {
		s.log.Warn("authorization cache full of live entries — clearing",
			zap.Int("entries", len(s.entries)), zap.Int("max", maxEntries))
		s.entries = make(map[string]entry)
	}
}

// invalidate makes every cached entry in ns for tenantID unreachable. An empty
// tenantID means the write was not attributable to one tenant — a
// platform-wide rule, or a caller that sent no tenant — so the whole namespace
// goes, across every tenant.
func (s *Store) invalidate(ns, tenantID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.invalidations++
	if tenantID == "" {
		s.globalGen[ns]++
		return
	}
	s.gen[ns+"|"+tenantID]++
}

// ── cached reads ─────────────────────────────────────────────────────────────

type grantResult struct {
	actions []string
	basis   string
}

// FindGrantedActions caches per (tenant, principal, entity).
//
// The returned slice is COPIED on the way out. The cached value is shared by
// every caller that hits the same key, and the handler appends to what it gets
// back (`allHeldActions = append(rbacActions, delegated...)`) — an append into
// a shared slice's spare capacity would let one request's evaluation mutate
// what the next one reads.
func (s *Store) FindGrantedActions(ctx context.Context, principalID, legalEntityID, tenantID string) ([]string, string, error) {
	return s.FindGrantedActionsScoped(ctx, principalID, legalEntityID, tenantID, "", "")
}

func (s *Store) FindGrantedActionsScoped(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID string) ([]string, string, error) {
	k := s.key(nsGrants, tenantID, principalID, legalEntityID, bookID, orgUnitID)
	if v, ok := s.load(k); ok {
		r := v.(grantResult)
		return copyOf(r.actions), r.basis, nil
	}
	actions, basis, err := s.inner.FindGrantedActionsScoped(ctx, principalID, legalEntityID, tenantID, bookID, orgUnitID)
	if err != nil {
		// Errors are never cached. A store outage is transient and caching it
		// would turn a blip into a fail-closed window of TTL length on every
		// affected key.
		return nil, "", err
	}
	s.save(k, grantResult{actions: copyOf(actions), basis: basis})
	return actions, basis, nil
}

// FindDelegatedActions caches per (tenant, principal, entity), same shape.
func (s *Store) FindDelegatedActions(ctx context.Context, principalID, legalEntityID, tenantID string) ([]string, string, error) {
	return s.FindDelegatedActionsScoped(ctx, principalID, legalEntityID, tenantID, "", "")
}

func (s *Store) FindDelegatedActionsScoped(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID string) ([]string, string, error) {
	k := s.key(nsDelegation, tenantID, principalID, legalEntityID, bookID, orgUnitID)
	if v, ok := s.load(k); ok {
		r := v.(grantResult)
		return copyOf(r.actions), r.basis, nil
	}
	actions, basis, err := s.inner.FindDelegatedActionsScoped(ctx, principalID, legalEntityID, tenantID, bookID, orgUnitID)
	if err != nil {
		return nil, "", err
	}
	s.save(k, grantResult{actions: copyOf(actions), basis: basis})
	return actions, basis, nil
}

type sodResult struct {
	conflicting string
	hasConflict bool
}

// CheckSoDConflict caches per (tenant, candidate action, held-action set).
//
// The held set is SORTED into the key, not used in argument order: the same
// set arriving in a different order is the same question, and keying on order
// would miss the cache for every request while still filling it.
func (s *Store) CheckSoDConflict(ctx context.Context, grantedActions []string, candidateAction, tenantID string) (string, bool, error) {
	k := s.key(nsSoD, tenantID, candidateAction, sortedJoin(grantedActions))
	if v, ok := s.load(k); ok {
		r := v.(sodResult)
		return r.conflicting, r.hasConflict, nil
	}
	conflicting, hasConflict, err := s.inner.CheckSoDConflict(ctx, grantedActions, candidateAction, tenantID)
	if err != nil {
		return "", false, err
	}
	s.save(k, sodResult{conflicting: conflicting, hasConflict: hasConflict})
	return conflicting, hasConflict, nil
}

// CheckOwnObjectSoD caches per (tenant, action). The narrowest key space of
// the four and the highest hit rate: it is a property of the action alone.
func (s *Store) CheckOwnObjectSoD(ctx context.Context, actionType, tenantID string) (bool, error) {
	k := s.key(nsSoD, tenantID, "own_object", actionType)
	if v, ok := s.load(k); ok {
		return v.(bool), nil
	}
	forbidden, err := s.inner.CheckOwnObjectSoD(ctx, actionType, tenantID)
	if err != nil {
		return false, err
	}
	s.save(k, forbidden)
	return forbidden, nil
}

// FindABACRules caches per (tenant, action). Almost always the empty slice,
// and that empty result is exactly what is worth caching — it is a database
// round-trip to learn that no rule guards this action.
func (s *Store) FindABACRules(ctx context.Context, actionType, tenantID string) ([]domain.ABACRule, error) {
	k := s.key(nsABAC, tenantID, actionType)
	if v, ok := s.load(k); ok {
		return v.([]domain.ABACRule), nil
	}
	rules, err := s.inner.FindABACRules(ctx, actionType, tenantID)
	if err != nil {
		return nil, err
	}
	// Stored and returned as-is: the evaluator only reads it, and every caller
	// gets the same read-only view.
	s.save(k, rules)
	return rules, nil
}

// FindPrincipalStatus caches per (tenant, principal) — layer 0 of every
// evaluation, so it is read on literally every /v1/authorize call and is worth
// caching for the same reason FindABACRules is: the answer is almost always
// "ACTIVE, no row", and that is a database round-trip to learn nothing changed.
//
// The TTL bound matters more here than on the other cached reads and is worth
// stating plainly: it is how long a principal SUSPENDED through another replica
// can still be authorized. That is the same window a revoked grant already has
// (see the package comment), it is five seconds by default, and
// AUTHZ_CACHE_TTL_SECONDS=0 removes it. A suspension applied by THIS process's
// consumer invalidates immediately and exactly.
func (s *Store) FindPrincipalStatus(ctx context.Context, principalID, tenantID string) (string, error) {
	k := s.key(nsPrincipal, tenantID, principalID)
	if v, ok := s.load(k); ok {
		return v.(string), nil
	}
	status, err := s.inner.FindPrincipalStatus(ctx, principalID, tenantID)
	if err != nil {
		return "", err
	}
	s.save(k, status)
	return status, nil
}

// ── writes: pass through, then invalidate ────────────────────────────────────

func (s *Store) CreateRole(ctx context.Context, params domain.CreateRoleParams) (*domain.Role, bool, error) {
	role, created, err := s.inner.CreateRole(ctx, params)
	if err == nil {
		s.invalidateGrantSources(params.TenantID)
	}
	return role, created, err
}

func (s *Store) SetRoleActive(ctx context.Context, roleID, tenantID string, active bool, expectedVersion int64) (*domain.Role, error) {
	role, err := s.inner.SetRoleActive(ctx, roleID, tenantID, active, expectedVersion)
	if err == nil {
		s.invalidateGrantSources(tenantID)
	}
	return role, err
}

func (s *Store) CreatePermissionBundle(ctx context.Context, params domain.CreatePermissionBundleParams) (*domain.PermissionBundle, bool, error) {
	bundle, created, err := s.inner.CreatePermissionBundle(ctx, params)
	if err == nil {
		// The bundle knows its role, not its tenant. Rather than resolve the
		// role's tenant with another query, invalidate across every tenant:
		// bundles change rarely, and a bundle is the definition of what a role
		// grants, so a stale one is the worst kind of stale entry to keep.
		//
		// Unconditional on err == nil, INCLUDING the replaced path: an upsert
		// that overwrote permitted_actions changed what the role grants just
		// as much as a fresh insert did.
		s.invalidateGrantSources("")
	}
	return bundle, created, err
}

// SetPermissionBundleActive invalidates on the same terms, and the
// invalidation is what makes the off switch mean anything within the TTL: a
// cached grant set would keep granting actions the operator just withdrew,
// for as long as the entry lived. Same reason SetSoDRuleActive invalidates
// nsSoD — a cached conflict would keep denying an action just un-blocked.
//
// Across every tenant, for the reason above: the bundle names a role, not a
// tenant, and this method deliberately does not spend a query resolving one.
func (s *Store) SetPermissionBundleActive(ctx context.Context, permissionBundleID, tenantID string, active bool, expectedVersion int64) (*domain.PermissionBundle, error) {
	bundle, err := s.inner.SetPermissionBundleActive(ctx, permissionBundleID, tenantID, active, expectedVersion)
	if err == nil {
		s.invalidateGrantSources("")
	}
	return bundle, err
}

func (s *Store) CreateRoleAssignment(ctx context.Context, params domain.CreateRoleAssignmentParams) (*domain.PrincipalRoleAssignment, error) {
	assignment, err := s.inner.CreateRoleAssignment(ctx, params)
	if err == nil {
		s.invalidateGrantSources("")
	}
	return assignment, err
}

func (s *Store) RevokeRoleAssignment(ctx context.Context, assignmentID, tenantID string) (*domain.PrincipalRoleAssignment, error) {
	assignment, err := s.inner.RevokeRoleAssignment(ctx, assignmentID, tenantID)
	if err == nil {
		s.invalidateGrantSources(tenantID)
	}
	return assignment, err
}

func (s *Store) CreateDelegatedAuthority(ctx context.Context, params domain.CreateDelegatedAuthorityParams) (*domain.DelegatedAuthority, error) {
	d, err := s.inner.CreateDelegatedAuthority(ctx, params)
	if err == nil {
		s.invalidate(nsDelegation, params.TenantID)
	}
	return d, err
}

func (s *Store) RevokeDelegatedAuthority(ctx context.Context, delegatedAuthorityID, tenantID string) (*domain.DelegatedAuthority, error) {
	d, err := s.inner.RevokeDelegatedAuthority(ctx, delegatedAuthorityID, tenantID)
	if err == nil {
		s.invalidate(nsDelegation, tenantID)
	}
	return d, err
}

func (s *Store) ProjectDelegation(ctx context.Context, params domain.ProjectDelegationParams) (*domain.DelegatedAuthority, error) {
	d, err := s.inner.ProjectDelegation(ctx, params)
	if err == nil {
		s.invalidate(nsDelegation, params.TenantID)
	}
	return d, err
}

// ProjectPrincipalStatus invalidates the principal namespace for the tenant.
//
// BOTH scopes, deliberately: the tenant's, and — via the empty-tenant call —
// the global counter that every key carries. FindPrincipalStatus is keyed on
// the tenant it was ASKED with, and a tenantless caller's entry is keyed under
// "" rather than under the tenant this event names. Invalidating only the
// named tenant would leave the 86 callers who send no tenant reading a stale
// ACTIVE for a principal that was just suspended — which is the majority of
// this endpoint's traffic and precisely the caller 000013's platform_scope
// hatch exists to gate.
func (s *Store) ProjectPrincipalStatus(ctx context.Context, params domain.ProjectPrincipalStatusParams) (*domain.PrincipalStatusProjection, error) {
	p, err := s.inner.ProjectPrincipalStatus(ctx, params)
	if err == nil {
		s.invalidate(nsPrincipal, params.TenantID)
		s.invalidate(nsPrincipal, "")
		// A delegator's standing gates the delegations they made (N-02), so
		// the cached delegation reads go too.
		s.invalidate(nsDelegation, params.TenantID)
		s.invalidate(nsDelegation, "")
	}
	return p, err
}

// FindGrantedActionsInTenant is not cached: it answers a segregation check in
// front of a privileged command, where a stale "no conflicting duty" is the
// wrong way to be wrong.
func (s *Store) FindGrantedActionsInTenant(ctx context.Context, principalID, tenantID string) ([]string, error) {
	if f, ok := s.inner.(interface {
		FindGrantedActionsInTenant(ctx context.Context, principalID, tenantID string) ([]string, error)
	}); ok {
		return f.FindGrantedActionsInTenant(ctx, principalID, tenantID)
	}
	return nil, domain.ErrStoreUnavailable
}

// FindDelegationCeilings is not cached: a ceiling is consulted only on a
// decision granted through a delegation that names an amount, and a stale
// ceiling would be the wrong way to be wrong.
func (s *Store) FindDelegationCeilings(ctx context.Context, principalID, legalEntityID, tenantID, actionType string) ([]domain.DelegationCeiling, error) {
	return s.inner.FindDelegationCeilings(ctx, principalID, legalEntityID, tenantID, actionType)
}

func (s *Store) RevokeProjectedDelegation(ctx context.Context, sourceService, sourceDelegationID, tenantID string, version int64) (*domain.DelegatedAuthority, error) {
	d, err := s.inner.RevokeProjectedDelegation(ctx, sourceService, sourceDelegationID, tenantID, version)
	if err == nil {
		s.invalidate(nsDelegation, tenantID)
	}
	return d, err
}

func (s *Store) CreateSoDRule(ctx context.Context, params domain.CreateSoDRuleParams) (*domain.SoDRule, error) {
	rule, err := s.inner.CreateSoDRule(ctx, params)
	if err == nil {
		// A nil TenantID is a PLATFORM-WIDE rule: it binds every tenant, so
		// passing "" here invalidates the SoD namespace across all of them.
		// Scoping this to the author's tenant would leave every other tenant
		// enforcing the old rule set for up to a TTL.
		s.invalidate(nsSoD, derefOrEmpty(params.TenantID))
	}
	return rule, err
}

func (s *Store) CreateABACRule(ctx context.Context, params domain.CreateABACRuleParams) (*domain.ABACRule, error) {
	rule, err := s.inner.CreateABACRule(ctx, params)
	if err == nil {
		s.invalidate(nsABAC, derefOrEmpty(params.TenantID))
	}
	return rule, err
}

// Invalidates nsSoD for the same reason CreateSoDRule does: retiring a rule
// changes what CheckSoDConflict answers, and a cached conflict would keep
// denying an action the operator has just stopped enforcing.
func (s *Store) SetSoDRuleActive(ctx context.Context, sodRuleID, tenantID string, active bool, expectedVersion int64) (*domain.SoDRule, error) {
	rule, err := s.inner.SetSoDRuleActive(ctx, sodRuleID, tenantID, active, expectedVersion)
	if err == nil {
		s.invalidate(nsSoD, tenantID)
	}
	return rule, err
}

func (s *Store) SetABACRuleActive(ctx context.Context, abacRuleID, tenantID string, active bool, expectedVersion int64) (*domain.ABACRule, error) {
	rule, err := s.inner.SetABACRuleActive(ctx, abacRuleID, tenantID, active, expectedVersion)
	if err == nil {
		s.invalidate(nsABAC, tenantID)
	}
	return rule, err
}

// InvalidateGrantSourcesForTenant drops the cached grant and delegation
// namespaces for one tenant, or for every tenant when tenantID is empty.
//
// ── WHY THIS IS EXPORTED, WHICH NOTHING ELSE HERE IS ────────────────────────
//
// Every other invalidation in this file is a side effect of a write that
// passed through this process. That is exactly the limitation the package
// comment states plainly: "A write through THIS process invalidates
// immediately and exactly; a write through ANOTHER replica, or directly
// against the database, is not seen until the entry expires. That makes the
// TTL the real bound on how long a revoked grant can still authorize."
//
// This is how that bound stops being the only mechanism. internal/events'
// lifecycle consumer calls it when an authoritative service announces a change
// to the grant graph — access-control-svc republishing a role or a permission
// bundle, tenant-entity-registry-svc changing an entity's standing or
// hierarchy. Those writes reach authorization-svc through ONE replica's admin
// API and are announced to all of them, so consuming the announcement is what
// converts a five-second staleness window on every other replica into broker
// latency.
//
// It is a cache concern rather than a store concern, which is why it lives
// here and why PgStore has no counterpart: there is nothing to invalidate
// without a cache. A deployment with AUTHZ_CACHE_TTL_SECONDS=0 has this called
// harmlessly and reads the database every time regardless.
func (s *Store) InvalidateGrantSourcesForTenant(tenantID string) {
	s.invalidateGrantSources(tenantID)
}

// InvalidateTenant drops every cached read for a tenant — grants,
// delegations, SoD and ABAC rules and principal status — or for every tenant
// when tenantID is empty. The GOV-03 InvalidateAuthorizationCache command and
// the per-replica invalidator use it: a policy-set change or an explicit
// invalidation must leave nothing stale behind.
func (s *Store) InvalidateTenant(tenantID string) {
	for _, ns := range []string{nsGrants, nsDelegation, nsSoD, nsABAC, nsPrincipal} {
		s.invalidate(ns, tenantID)
	}
}

// invalidateGrantSources drops BOTH the grants and the delegation namespaces.
//
// Delegation too, always: FindDelegatedActions resolves the delegator's own
// role assignments, so a change to any role, bundle or assignment changes what
// every delegation from that principal confers. Invalidating only nsGrants
// would leave a revoked role still reachable through a delegation of it —
// which is the same hole, one layer down.
func (s *Store) invalidateGrantSources(tenantID string) {
	s.invalidate(nsGrants, tenantID)
	s.invalidate(nsDelegation, tenantID)
}

// ── uncached pass-throughs ───────────────────────────────────────────────────
//
// Reads whose callers are admin/console paths rather than the evaluation hot
// path, plus the two access_decision_log methods. RecordAccessDecision in
// particular MUST NOT be cached in any form — see the package comment.

func (s *Store) FindRoleByID(ctx context.Context, roleID string) (*domain.Role, error) {
	return s.inner.FindRoleByID(ctx, roleID)
}

func (s *Store) ListRoleAssignments(ctx context.Context, tenantID, principalID, roleID string, activeOnly bool) ([]domain.PrincipalRoleAssignment, error) {
	return s.inner.ListRoleAssignments(ctx, tenantID, principalID, roleID, activeOnly)
}

// QueryRoleAssignments is a paged read for access reviews; not cached.
func (s *Store) QueryRoleAssignments(ctx context.Context, q domain.AssignmentQuery) ([]domain.PrincipalRoleAssignment, error) {
	if f, ok := s.inner.(interface {
		QueryRoleAssignments(ctx context.Context, q domain.AssignmentQuery) ([]domain.PrincipalRoleAssignment, error)
	}); ok {
		return f.QueryRoleAssignments(ctx, q)
	}
	return nil, domain.ErrStoreUnavailable
}

// ScheduleRoleAssignmentEnd moves an assignment's end earlier, so cached grant
// sources are invalidated like any revoke: a cached grant must not outlive the
// end the store now records.
func (s *Store) ScheduleRoleAssignmentEnd(ctx context.Context, assignmentID, tenantID string, at time.Time) (*domain.PrincipalRoleAssignment, error) {
	f, ok := s.inner.(interface {
		ScheduleRoleAssignmentEnd(ctx context.Context, assignmentID, tenantID string, at time.Time) (*domain.PrincipalRoleAssignment, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	a, err := f.ScheduleRoleAssignmentEnd(ctx, assignmentID, tenantID, at)
	if err == nil {
		s.invalidateGrantSources(tenantID)
	}
	return a, err
}

// FindGrantingAssignments is the attribution read for an RBAC grant. Cached in
// the grants namespace, so any role, bundle or assignment change drops it with
// the grant reads it mirrors.
func (s *Store) FindGrantingAssignments(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID, actionType string) ([]domain.GrantingAssignment, error) {
	f, ok := s.inner.(interface {
		FindGrantingAssignments(ctx context.Context, principalID, legalEntityID, tenantID, bookID, orgUnitID, actionType string) ([]domain.GrantingAssignment, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	k := s.key(nsGrants, tenantID, "granting", principalID, legalEntityID, bookID, orgUnitID, actionType)
	if v, ok := s.load(k); ok {
		return v.([]domain.GrantingAssignment), nil
	}
	out, err := f.FindGrantingAssignments(ctx, principalID, legalEntityID, tenantID, bookID, orgUnitID, actionType)
	if err != nil {
		return nil, err
	}
	s.save(k, out)
	return out, nil
}

// FindDelegationSource is the attribution read for a delegated decision; not
// cached, and forwarded explicitly because the handler finds it by assertion.
func (s *Store) FindDelegationSource(ctx context.Context, delegatePrincipalID, legalEntityID, tenantID, bookID, orgUnitID, actionType string) (string, string, error) {
	f, ok := s.inner.(interface {
		FindDelegationSource(ctx context.Context, delegatePrincipalID, legalEntityID, tenantID, bookID, orgUnitID, actionType string) (string, string, error)
	})
	if !ok {
		return "", "", domain.ErrStoreUnavailable
	}
	return f.FindDelegationSource(ctx, delegatePrincipalID, legalEntityID, tenantID, bookID, orgUnitID, actionType)
}

// FindDelegationFrom passes through uncached: a delegation question names
// one delegator and must see a revocation at once.
func (s *Store) FindDelegationFrom(ctx context.Context, delegatePrincipalID, delegatorPrincipalID, legalEntityID, tenantID, actionType string) (string, error) {
	f, ok := s.inner.(interface {
		FindDelegationFrom(ctx context.Context, delegatePrincipalID, delegatorPrincipalID, legalEntityID, tenantID, actionType string) (string, error)
	})
	if !ok {
		return "", domain.ErrStoreUnavailable
	}
	return f.FindDelegationFrom(ctx, delegatePrincipalID, delegatorPrincipalID, legalEntityID, tenantID, actionType)
}

// DecideRoleAssignment approves or rejects a pending privileged assignment.
// An approval starts granting, so cached grant sources are dropped.
func (s *Store) DecideRoleAssignment(ctx context.Context, assignmentID, tenantID, decision, deciderPrincipalID string) (*domain.PrincipalRoleAssignment, error) {
	f, ok := s.inner.(interface {
		DecideRoleAssignment(ctx context.Context, assignmentID, tenantID, decision, deciderPrincipalID string) (*domain.PrincipalRoleAssignment, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	a, err := f.DecideRoleAssignment(ctx, assignmentID, tenantID, decision, deciderPrincipalID)
	if err == nil {
		s.invalidateGrantSources(tenantID)
	}
	return a, err
}

// SuspendRoleAssignment and ResumeRoleAssignment stop and restart a grant
// (000037), so cached grant sources are dropped like any revoke or approval.
func (s *Store) SuspendRoleAssignment(ctx context.Context, assignmentID, tenantID, suspendedBy, reason string) (*domain.PrincipalRoleAssignment, error) {
	f, ok := s.inner.(interface {
		SuspendRoleAssignment(ctx context.Context, assignmentID, tenantID, suspendedBy, reason string) (*domain.PrincipalRoleAssignment, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	a, err := f.SuspendRoleAssignment(ctx, assignmentID, tenantID, suspendedBy, reason)
	if err == nil {
		s.invalidateGrantSources(tenantID)
	}
	return a, err
}

func (s *Store) ResumeRoleAssignment(ctx context.Context, assignmentID, tenantID, actor, reason string) (*domain.PrincipalRoleAssignment, error) {
	f, ok := s.inner.(interface {
		ResumeRoleAssignment(ctx context.Context, assignmentID, tenantID, actor, reason string) (*domain.PrincipalRoleAssignment, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	a, err := f.ResumeRoleAssignment(ctx, assignmentID, tenantID, actor, reason)
	if err == nil {
		s.invalidateGrantSources(tenantID)
	}
	return a, err
}

// ListAssignmentSuspensions and QueryAssignmentsAsOf are reads for audit,
// never a decision: forwarded uncached.
func (s *Store) ListAssignmentSuspensions(ctx context.Context, assignmentID, tenantID string) ([]domain.AssignmentSuspension, error) {
	f, ok := s.inner.(interface {
		ListAssignmentSuspensions(ctx context.Context, assignmentID, tenantID string) ([]domain.AssignmentSuspension, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.ListAssignmentSuspensions(ctx, assignmentID, tenantID)
}

func (s *Store) QueryAssignmentsAsOf(ctx context.Context, q domain.AssignmentsAsOfQuery) ([]domain.PrincipalRoleAssignment, error) {
	f, ok := s.inner.(interface {
		QueryAssignmentsAsOf(ctx context.Context, q domain.AssignmentsAsOfQuery) ([]domain.PrincipalRoleAssignment, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.QueryAssignmentsAsOf(ctx, q)
}

// FindRoleAssignmentsAsOf is a history read for audit, never a decision:
// forwarded uncached.
func (s *Store) FindRoleAssignmentsAsOf(ctx context.Context, tenantID, principalID string, asOf time.Time) ([]domain.PrincipalRoleAssignment, error) {
	f, ok := s.inner.(interface {
		FindRoleAssignmentsAsOf(ctx context.Context, tenantID, principalID string, asOf time.Time) ([]domain.PrincipalRoleAssignment, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.FindRoleAssignmentsAsOf(ctx, tenantID, principalID, asOf)
}

// The GOV-04 exception lifecycle and its evaluation read are forwarded
// uncached: an exception must stop applying the instant it is revoked or
// expires, and FindActiveSoDException evaluates the time itself.
func (s *Store) sodExceptions() (interface {
	CreateSoDException(ctx context.Context, p domain.CreateSoDExceptionParams) (*domain.SoDException, error)
	FindSoDException(ctx context.Context, id, tenantID string) (*domain.SoDException, error)
	ListSoDExceptions(ctx context.Context, tenantID, principalID, status string) ([]domain.SoDException, error)
	TransitionSoDException(ctx context.Context, id, tenantID, from, to, actor string) (*domain.SoDException, error)
	FindActiveSoDException(ctx context.Context, principalID, tenantID, actionA, actionB string) (*domain.SoDException, error)
}, bool) {
	f, ok := s.inner.(interface {
		CreateSoDException(ctx context.Context, p domain.CreateSoDExceptionParams) (*domain.SoDException, error)
		FindSoDException(ctx context.Context, id, tenantID string) (*domain.SoDException, error)
		ListSoDExceptions(ctx context.Context, tenantID, principalID, status string) ([]domain.SoDException, error)
		TransitionSoDException(ctx context.Context, id, tenantID, from, to, actor string) (*domain.SoDException, error)
		FindActiveSoDException(ctx context.Context, principalID, tenantID, actionA, actionB string) (*domain.SoDException, error)
	})
	return f, ok
}

func (s *Store) CreateSoDException(ctx context.Context, p domain.CreateSoDExceptionParams) (*domain.SoDException, error) {
	f, ok := s.sodExceptions()
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.CreateSoDException(ctx, p)
}

func (s *Store) FindSoDException(ctx context.Context, id, tenantID string) (*domain.SoDException, error) {
	f, ok := s.sodExceptions()
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.FindSoDException(ctx, id, tenantID)
}

func (s *Store) ListSoDExceptions(ctx context.Context, tenantID, principalID, status string) ([]domain.SoDException, error) {
	f, ok := s.sodExceptions()
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.ListSoDExceptions(ctx, tenantID, principalID, status)
}

func (s *Store) TransitionSoDException(ctx context.Context, id, tenantID, from, to, actor string) (*domain.SoDException, error) {
	f, ok := s.sodExceptions()
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.TransitionSoDException(ctx, id, tenantID, from, to, actor)
}

// FindActiveSoDException fails closed without the capability: an error, so
// the decision is a 503 rather than a conflict silently excepted or not.
func (s *Store) FindActiveSoDException(ctx context.Context, principalID, tenantID, actionA, actionB string) (*domain.SoDException, error) {
	f, ok := s.sodExceptions()
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.FindActiveSoDException(ctx, principalID, tenantID, actionA, actionB)
}

// EmitEvent forwards an outbox write (GOV-03 cache invalidation command).
func (s *Store) EmitEvent(ctx context.Context, m domain.OutboxMessage) error {
	f, ok := s.inner.(interface {
		EmitEvent(ctx context.Context, m domain.OutboxMessage) error
	})
	if !ok {
		return domain.ErrStoreUnavailable
	}
	return f.EmitEvent(ctx, m)
}

// FindEntityStatus is not cached: it is one indexed read, and a dissolution
// must take effect on the next decision, not after a TTL.
func (s *Store) FindEntityStatus(ctx context.Context, legalEntityID, tenantID string) (string, error) {
	return s.inner.FindEntityStatus(ctx, legalEntityID, tenantID)
}

func (s *Store) ProjectEntityStatus(ctx context.Context, params domain.ProjectEntityStatusParams) error {
	return s.inner.ProjectEntityStatus(ctx, params)
}

// subjectMerger is the optional inner capability behind RepointMergedSubject;
// optional so the many Inner test doubles need not grow a method they never use.
type subjectMerger interface {
	RepointMergedSubject(ctx context.Context, params domain.RepointMergedSubjectParams) (int, error)
}

// RepointMergedSubject moves a merged duplicate's assignments to its survivor
// (identity.subject.merged) and drops the tenant's cached grant sources, so
// neither subject is answered from the pre-merge grants.
func (s *Store) RepointMergedSubject(ctx context.Context, params domain.RepointMergedSubjectParams) (int, error) {
	m, ok := s.inner.(subjectMerger)
	if !ok {
		return 0, fmt.Errorf("%w: the inner store cannot re-point a merged subject", domain.ErrStoreUnavailable)
	}
	n, err := m.RepointMergedSubject(ctx, params)
	if err == nil {
		s.InvalidateGrantSourcesForTenant(params.TenantID)
	}
	return n, err
}

// FindEntityTenant memoises positive answers only. An entity never changes
// tenant, so a known owner is kept for the life of the process; an unknown
// one is asked again every time, because the registry's entity.created can
// arrive at any moment and must start scoping decisions when it does.
func (s *Store) FindEntityTenant(ctx context.Context, legalEntityID string) (string, error) {
	if v, ok := s.entityTenants.Load(legalEntityID); ok {
		return v.(string), nil
	}
	tenantID, err := s.inner.FindEntityTenant(ctx, legalEntityID)
	if err == nil && tenantID != "" {
		s.entityTenants.Store(legalEntityID, tenantID)
	}
	return tenantID, err
}

// FindPrincipalTenants is not cached: it runs only for an entity the
// projection has not heard of, and a grant made a second ago must count.
func (s *Store) FindPrincipalTenants(ctx context.Context, principalID string) ([]string, error) {
	return s.inner.FindPrincipalTenants(ctx, principalID)
}

// FindRoleAssignmentByID and FindPermissionBundleByID are the pre-reads behind
// the handler's platform-scope and own-role checks. Admin reads, uncached, and
// forwarded explicitly: the handler finds them by type assertion on THIS type,
// so without these the checks would see no capability and answer 503.
func (s *Store) FindRoleAssignmentByID(ctx context.Context, assignmentID, tenantID string) (*domain.PrincipalRoleAssignment, error) {
	f, ok := s.inner.(interface {
		FindRoleAssignmentByID(ctx context.Context, assignmentID, tenantID string) (*domain.PrincipalRoleAssignment, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.FindRoleAssignmentByID(ctx, assignmentID, tenantID)
}

func (s *Store) FindPermissionBundleByID(ctx context.Context, permissionBundleID, tenantID string) (*domain.PermissionBundle, error) {
	f, ok := s.inner.(interface {
		FindPermissionBundleByID(ctx context.Context, permissionBundleID, tenantID string) (*domain.PermissionBundle, error)
	})
	if !ok {
		return nil, domain.ErrStoreUnavailable
	}
	return f.FindPermissionBundleByID(ctx, permissionBundleID, tenantID)
}

func (s *Store) FindDelegatedAuthorityByID(ctx context.Context, delegatedAuthorityID, tenantID string) (*domain.DelegatedAuthority, error) {
	return s.inner.FindDelegatedAuthorityByID(ctx, delegatedAuthorityID, tenantID)
}

// ListRoles and ListDelegatedAuthorities are admin catalogue reads, not
// evaluation reads, so they pass straight through uncached — same as the other
// List* methods here. Caching them would put staleness in the one place an
// operator looks to confirm a write landed, and save nothing: no request path
// calls them.
func (s *Store) ListRoles(ctx context.Context, tenantID string, activeOnly bool) ([]domain.Role, error) {
	return s.inner.ListRoles(ctx, tenantID, activeOnly)
}

func (s *Store) ListDelegatedAuthorities(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.DelegatedAuthority, error) {
	return s.inner.ListDelegatedAuthorities(ctx, tenantID, principalID, activeOnly)
}

// ListPermissionBundles is uncached for the same reason, and one more specific
// to it: it is the read an operator uses to confirm which actions a role now
// grants, immediately after changing them. FindGrantedActions is the cached
// path over this same table, so the speed is already where it is needed.
func (s *Store) ListPermissionBundles(ctx context.Context, roleID, tenantID string) ([]domain.PermissionBundle, error) {
	return s.inner.ListPermissionBundles(ctx, roleID, tenantID)
}

func (s *Store) ListSoDRules(ctx context.Context, tenantID string) ([]domain.SoDRule, error) {
	return s.inner.ListSoDRules(ctx, tenantID)
}

func (s *Store) ListABACRules(ctx context.Context, tenantID, actionType string) ([]domain.ABACRule, error) {
	return s.inner.ListABACRules(ctx, tenantID, actionType)
}

func (s *Store) RecordAccessDecision(ctx context.Context, params domain.RecordAccessDecisionParams) (*domain.AccessDecisionLog, error) {
	return s.inner.RecordAccessDecision(ctx, params)
}

func (s *Store) FindAccessDecisionByID(ctx context.Context, accessDecisionID, tenantID string) (*domain.AccessDecisionLog, error) {
	return s.inner.FindAccessDecisionByID(ctx, accessDecisionID, tenantID)
}

// ListAccessDecisions is deliberately UNCACHED, and it is the one place in
// this file where that is a correctness requirement rather than a judgement
// about hit rates.
//
// This is the audit read. Its purpose is to state what the log contains right
// now, and a cached page would answer with what it contained up to a TTL ago —
// so a decision recorded seconds before an auditor looked could be absent from
// the answer they were given. It is also append-only and paged newest-first,
// so page one changes on essentially every request and would never hit anyway.
func (s *Store) ListAccessDecisions(ctx context.Context, tenantID string, params domain.ListAccessDecisionsParams) (*domain.AccessDecisionPage, error) {
	return s.inner.ListAccessDecisions(ctx, tenantID, params)
}

func (s *Store) CreatePrivilegedSession(ctx context.Context, params domain.CreatePrivilegedSessionParams) (*domain.PrivilegedSession, error) {
	return s.inner.CreatePrivilegedSession(ctx, params)
}

func (s *Store) FindPrivilegedSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.PrivilegedSession, error) {
	return s.inner.FindPrivilegedSessionByID(ctx, sessionID, tenantID)
}

func (s *Store) ListPrivilegedSessions(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.PrivilegedSession, error) {
	return s.inner.ListPrivilegedSessions(ctx, tenantID, principalID, activeOnly)
}

func (s *Store) RevokePrivilegedSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.PrivilegedSession, error) {
	return s.inner.RevokePrivilegedSession(ctx, sessionID, tenantID, revokedBy)
}

// DecidePrivilegedSession and ReviewSession are uncached writes; sessions are
// read uncached at decision time, so an approval grants from the next call.
func (s *Store) DecidePrivilegedSession(ctx context.Context, sessionID, tenantID, approver string, approve bool, stepUp *domain.StepUpEvidence) (*domain.PrivilegedSession, error) {
	return s.inner.DecidePrivilegedSession(ctx, sessionID, tenantID, approver, approve, stepUp)
}

func (s *Store) ReviewSession(ctx context.Context, kind, sessionID, tenantID, reviewer, outcome, notes string) error {
	return s.inner.ReviewSession(ctx, kind, sessionID, tenantID, reviewer, outcome, notes)
}

func (s *Store) CreateBreakGlassSession(ctx context.Context, params domain.CreateBreakGlassSessionParams) (*domain.BreakGlassSession, error) {
	return s.inner.CreateBreakGlassSession(ctx, params)
}

func (s *Store) FindBreakGlassSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.BreakGlassSession, error) {
	return s.inner.FindBreakGlassSessionByID(ctx, sessionID, tenantID)
}

func (s *Store) ListBreakGlassSessions(ctx context.Context, tenantID, principalID string, activeOnly bool) ([]domain.BreakGlassSession, error) {
	return s.inner.ListBreakGlassSessions(ctx, tenantID, principalID, activeOnly)
}

func (s *Store) RevokeBreakGlassSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.BreakGlassSession, error) {
	return s.inner.RevokeBreakGlassSession(ctx, sessionID, tenantID, revokedBy)
}

func (s *Store) CreateSupportSession(ctx context.Context, params domain.CreateSupportSessionParams) (*domain.SupportSession, error) {
	return s.inner.CreateSupportSession(ctx, params)
}

// supportGranter is the optional inner capability behind support sessions made
// from identity support grants (000049); optional for the same reason as
// subjectMerger.
type supportGranter interface {
	CreateSupportSessionFromGrant(ctx context.Context, p domain.GrantSupportSessionParams) (*domain.SupportSession, bool, error)
	RevokeSupportSessionByContext(ctx context.Context, tenantID, supportContextID, revokedBy string) (bool, error)
	FindSupportSessionByContextID(ctx context.Context, supportContextID, tenantID string) (*domain.SupportSession, error)
}

func (s *Store) granter() (supportGranter, error) {
	g, ok := s.inner.(supportGranter)
	if !ok {
		return nil, fmt.Errorf("%w: the inner store cannot hold support sessions made from grants", domain.ErrStoreUnavailable)
	}
	return g, nil
}

// CreateSupportSessionFromGrant: see PgStore. Not cached: a session lookup is
// read per decision, so a revocation applies at once.
func (s *Store) CreateSupportSessionFromGrant(ctx context.Context, p domain.GrantSupportSessionParams) (*domain.SupportSession, bool, error) {
	g, err := s.granter()
	if err != nil {
		return nil, false, err
	}
	return g.CreateSupportSessionFromGrant(ctx, p)
}

func (s *Store) RevokeSupportSessionByContext(ctx context.Context, tenantID, supportContextID, revokedBy string) (bool, error) {
	g, err := s.granter()
	if err != nil {
		return false, err
	}
	return g.RevokeSupportSessionByContext(ctx, tenantID, supportContextID, revokedBy)
}

func (s *Store) FindSupportSessionByContextID(ctx context.Context, supportContextID, tenantID string) (*domain.SupportSession, error) {
	g, err := s.granter()
	if err != nil {
		return nil, err
	}
	return g.FindSupportSessionByContextID(ctx, supportContextID, tenantID)
}

func (s *Store) FindSupportSessionByID(ctx context.Context, sessionID, tenantID string) (*domain.SupportSession, error) {
	return s.inner.FindSupportSessionByID(ctx, sessionID, tenantID)
}

func (s *Store) ListSupportSessions(ctx context.Context, tenantID string, activeOnly bool) ([]domain.SupportSession, error) {
	return s.inner.ListSupportSessions(ctx, tenantID, activeOnly)
}

func (s *Store) RevokeSupportSession(ctx context.Context, sessionID, tenantID, revokedBy string) (*domain.SupportSession, error) {
	return s.inner.RevokeSupportSession(ctx, sessionID, tenantID, revokedBy)
}

func (s *Store) CreateAuthorityLimit(ctx context.Context, params domain.CreateAuthorityLimitParams) (*domain.AuthorityLimit, error) {
	return s.inner.CreateAuthorityLimit(ctx, params)
}

func (s *Store) FindAuthorityLimitByID(ctx context.Context, limitID, tenantID string) (*domain.AuthorityLimit, error) {
	return s.inner.FindAuthorityLimitByID(ctx, limitID, tenantID)
}

func (s *Store) ListAuthorityLimits(ctx context.Context, tenantID string, principalID, roleID, authorityType string) ([]domain.AuthorityLimit, error) {
	return s.inner.ListAuthorityLimits(ctx, tenantID, principalID, roleID, authorityType)
}

func (s *Store) FindWorkloadBinding(ctx context.Context, workloadID, tenantID string) (*domain.WorkloadBinding, error) {
	return s.inner.FindWorkloadBinding(ctx, workloadID, tenantID)
}

func (s *Store) CreateWorkloadBinding(ctx context.Context, binding domain.WorkloadBinding) (*domain.WorkloadBinding, error) {
	return s.inner.CreateWorkloadBinding(ctx, binding)
}

// ── helpers ──────────────────────────────────────────────────────────────────

func copyOf(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// sortedJoin renders a set of actions as an order-independent key fragment.
// The input is copied first — the caller's slice is the handler's live
// allHeldActions, and sorting it in place would reorder what the handler goes
// on to use.
func sortedJoin(in []string) string {
	if len(in) == 0 {
		return ""
	}
	cp := copyOf(in)
	sort.Strings(cp)
	return strings.Join(cp, ",")
}

func derefOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
