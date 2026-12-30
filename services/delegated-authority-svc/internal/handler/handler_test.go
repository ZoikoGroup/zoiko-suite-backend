package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/delegated-authority-svc/internal/domain"
	"zoiko.io/delegated-authority-svc/internal/events"
	"zoiko.io/delegated-authority-svc/internal/handler"
	"zoiko.io/delegated-authority-svc/internal/middleware"
	"zoiko.io/delegated-authority-svc/internal/store"
)

// ── stubs ─────────────────────────────────────────────────────────────────────

// stubStore also records the lifecycle events, because that is where they are
// produced now: the real store enqueues each one into the outbox inside the
// same transaction as the state change, so a stub that let the handler publish
// would be testing a code path the service no longer has.
type stubStore struct {
	byID          map[string]*domain.DelegationGrant
	byCorrelation map[string]*domain.DelegationGrant

	events   []string
	refusals []string

	// Evidence reads (evidence_test.go).
	refusedRows   []domain.RefusedEscalation
	history       []domain.HistoryEntry
	historyAsked  []domain.HistoryFilter
	refusalsAsked []domain.RefusedEscalationFilter
	summaryAsked  []domain.SummaryFilter
}

func newStubStore() *stubStore {
	return &stubStore{byID: make(map[string]*domain.DelegationGrant), byCorrelation: make(map[string]*domain.DelegationGrant)}
}

func (s *stubStore) countEvents(eventType string) int {
	n := 0
	for _, e := range s.events {
		if e == eventType {
			n++
		}
	}
	return n
}

func (s *stubStore) CreateDelegation(_ context.Context, d *domain.DelegationGrant) (bool, error) {
	if existing, ok := s.byCorrelation[d.CorrelationID]; ok {
		*d = *existing
		return false, nil
	}
	d.Version = 1
	cp := *d
	s.byID[d.DelegationID] = &cp
	s.byCorrelation[d.CorrelationID] = &cp
	if d.Status == domain.DelegationStatusActive {
		s.events = append(s.events, events.EventDelegated)
	}
	return true, nil
}

func (s *stubStore) ExpireDue(_ context.Context) ([]domain.DelegationGrant, error) {
	var out []domain.DelegationGrant
	now := time.Now().UTC()
	for _, d := range s.byID {
		if d.Status == domain.DelegationStatusActive && d.EffectiveTo.Before(now) {
			d.Status = domain.DelegationStatusExpired
			d.ExpiredAt = &now
			d.UpdatedAt = now
			out = append(out, *d)
			s.events = append(s.events, events.EventExpired)
		}
	}
	return out, nil
}

func (s *stubStore) GetDelegation(_ context.Context, delegationID string) (*domain.DelegationGrant, error) {
	d, ok := s.byID[delegationID]
	if !ok {
		return nil, domain.ErrDelegationNotFound
	}
	cp := *d
	return &cp, nil
}

// ListDelegations applies the filter for real.
//
// It deliberately does NOT just return everything. The defect this service
// had was an unscoped read returning the whole tenant's register, and the fix
// is a filter the handler populates -- so a stub that ignored the filter would
// make the test for that fix pass without the fix being present.
func (s *stubStore) ListDelegations(_ context.Context, f domain.ListDelegationsFilter) ([]domain.DelegationGrant, error) {
	var out []domain.DelegationGrant
	for _, d := range s.byID {
		if f.LegalEntityID != "" && d.LegalEntityID != f.LegalEntityID {
			continue
		}
		if f.DelegatorPrincipalID != "" && d.DelegatorPrincipalID != f.DelegatorPrincipalID {
			continue
		}
		if f.DelegatePrincipalID != "" && d.DelegatePrincipalID != f.DelegatePrincipalID {
			continue
		}
		if f.Status != "" && string(d.Status) != f.Status {
			continue
		}
		if f.SelfPrincipalID != "" &&
			d.DelegatorPrincipalID != f.SelfPrincipalID && d.DelegatePrincipalID != f.SelfPrincipalID {
			continue
		}
		out = append(out, *d)
	}
	// Deterministic order so paging assertions mean something.
	sort.Slice(out, func(i, j int) bool { return out[i].DelegationID > out[j].DelegationID })
	if f.AfterCreatedAt != nil { // keyset: the stub orders by id alone
		kept := out[:0]
		for _, d := range out {
			if d.DelegationID < f.AfterID {
				kept = append(kept, d)
			}
		}
		out = kept
	}
	if f.Offset > 0 {
		if f.Offset >= len(out) {
			return nil, nil
		}
		out = out[f.Offset:]
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

// Transition mirrors the real store's rules: version required and current,
// legal from the current state, no re-entry to ACTIVE once the window ended.
func (s *stubStore) Transition(_ context.Context, delegationID string, kind store.TransitionKind, in domain.TransitionInput) (*domain.DelegationGrant, error) {
	d, ok := s.byID[delegationID]
	if !ok {
		return nil, domain.ErrDelegationNotFound
	}
	if in.ExpectedVersion <= 0 {
		return nil, domain.ErrVersionRequired
	}
	now := time.Now().UTC()
	from := map[store.TransitionKind][]domain.DelegationStatus{
		store.Activate: {domain.DelegationStatusProposed},
		store.Suspend:  {domain.DelegationStatusActive},
		store.Resume:   {domain.DelegationStatusSuspended},
		store.Revoke:   {domain.DelegationStatusProposed, domain.DelegationStatusActive, domain.DelegationStatusSuspended},
		store.Extend:   {domain.DelegationStatusActive},
		// RequestApproval: an approval-bound PROPOSED grant only (approval_test.go).
		store.RequestApproval: {domain.DelegationStatusProposed},
	}[kind]
	legal := false
	for _, st := range from {
		legal = legal || d.Status == st
	}
	if !legal {
		if kind == store.Extend {
			return nil, domain.ErrCannotExtend
		}
		return nil, domain.ErrInvalidTransition
	}
	if d.Version != in.ExpectedVersion {
		return nil, domain.ErrVersionMismatch
	}
	if kind == store.RequestApproval && !d.WorkflowBound {
		return nil, domain.ErrInvalidTransition
	}
	if (kind == store.Activate || kind == store.Resume || kind == store.Extend || kind == store.RequestApproval) && !d.EffectiveTo.After(now) {
		return nil, domain.ErrLapsed
	}
	actor := in.ActorPrincipalID
	reason := in.Reason
	switch kind {
	case store.Activate:
		method := in.ApprovalMethod
		approver := actor
		if in.ApprovedByPrincipalID != "" {
			approver = in.ApprovedByPrincipalID
		}
		d.Status, d.ApprovedByPrincipalID, d.ApprovedAt, d.ApprovalMethod = domain.DelegationStatusActive, &approver, &now, &method
		s.events = append(s.events, events.EventDelegated)
	case store.RequestApproval:
		wid, approver := in.WorkflowID, in.WorkflowApproverID
		d.ApprovalWorkflowID, d.ApprovalWorkflowApproverID = &wid, &approver
	case store.Suspend:
		d.Status, d.SuspendedByPrincipalID, d.SuspendedAt, d.SuspensionReason = domain.DelegationStatusSuspended, &actor, &now, &reason
		s.events = append(s.events, events.EventSuspended)
	case store.Resume:
		d.Status = domain.DelegationStatusActive
		s.events = append(s.events, events.EventResumed)
	case store.Revoke:
		d.Status, d.RevokedByPrincipalID, d.RevokedAt, d.RevocationReason = domain.DelegationStatusRevoked, &actor, &now, &reason
		s.events = append(s.events, events.EventRevoked)
	case store.Extend:
		d.EffectiveTo = in.NewEffectiveTo
		s.events = append(s.events, events.EventExtended)
	}
	d.UpdatedAt = now
	d.Version++
	cp := *d
	return &cp, nil
}

func (s *stubStore) ListEffectiveAsOf(_ context.Context, f domain.ListDelegationsFilter, asOf time.Time) ([]domain.DelegationGrant, error) {
	var out []domain.DelegationGrant
	for _, d := range s.byID {
		if d.Status == domain.DelegationStatusActive && !d.EffectiveFrom.After(asOf) && d.EffectiveTo.After(asOf) {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (s *stubStore) RecordRefusedEscalation(_ context.Context, r *domain.RefusedEscalation) error {
	s.refusals = append(s.refusals, r.RefusalReason)
	s.refusedRows = append(s.refusedRows, *r)
	return nil
}

// ListHistory filters the seeded history rows the way the real store does
// (scope by grant, entity or party), so a test of the scoping means something.
func (s *stubStore) ListHistory(_ context.Context, f domain.HistoryFilter) ([]domain.HistoryEntry, error) {
	s.historyAsked = append(s.historyAsked, f)
	var out []domain.HistoryEntry
	for _, e := range s.history {
		if f.DelegationID != "" && e.DelegationID != f.DelegationID {
			continue
		}
		if f.LegalEntityID != "" && e.LegalEntityID != f.LegalEntityID {
			continue
		}
		if f.SelfPrincipalID != "" && e.DelegatorPrincipalID != f.SelfPrincipalID && e.DelegatePrincipalID != f.SelfPrincipalID {
			continue
		}
		if f.Transition != "" && e.Transition != f.Transition {
			continue
		}
		if f.AfterHistoryID > 0 && e.HistoryID >= f.AfterHistoryID {
			continue
		}
		out = append(out, e)
	}
	if f.DelegationID == "" {
		sort.Slice(out, func(i, j int) bool { return out[i].HistoryID > out[j].HistoryID })
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (s *stubStore) ListRefusals(_ context.Context, f domain.RefusedEscalationFilter) ([]domain.RefusedEscalation, error) {
	s.refusalsAsked = append(s.refusalsAsked, f)
	var out []domain.RefusedEscalation
	for _, r := range s.refusedRows {
		if f.LegalEntityID != "" && r.LegalEntityID != f.LegalEntityID {
			continue
		}
		if f.SelfPrincipalID != "" && r.CallerPrincipalID != f.SelfPrincipalID && r.DelegatorPrincipalID != f.SelfPrincipalID {
			continue
		}
		if f.RefusalReason != "" && r.RefusalReason != f.RefusalReason {
			continue
		}
		out = append(out, r)
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (s *stubStore) Summary(_ context.Context, f domain.SummaryFilter) (*domain.DelegationSummary, error) {
	s.summaryAsked = append(s.summaryAsked, f)
	sum := &domain.DelegationSummary{Scope: "self", LegalEntityID: f.LegalEntityID, ByStatus: map[string]int64{},
		ExpiringWithinDays: int(f.ExpiringWithin / (24 * time.Hour))}
	if f.LegalEntityID != "" {
		sum.Scope = "entity"
	}
	for _, d := range s.byID {
		if f.LegalEntityID != "" && d.LegalEntityID != f.LegalEntityID {
			continue
		}
		if f.SelfPrincipalID != "" && d.DelegatorPrincipalID != f.SelfPrincipalID && d.DelegatePrincipalID != f.SelfPrincipalID {
			continue
		}
		sum.Total++
		sum.ByStatus[string(d.Status)]++
	}
	return sum, nil
}

func (s *stubStore) ExplainDelegationChain(_ context.Context, _, _, _, _, _ string) ([]domain.DelegationChainStep, error) {
	return nil, nil
}

func (s *stubStore) CheckOverlap(_ context.Context, _, _, delegatePrincipalID, actionType string, effectiveFrom, effectiveTo time.Time, correlationID, delegationID string) error {
	for _, d := range s.byID {
		if d.DelegationID == delegationID {
			continue
		}
		if d.Status == domain.DelegationStatusActive &&
			d.DelegatePrincipalID == delegatePrincipalID &&
			d.ActionType == actionType &&
			d.EffectiveFrom.Before(effectiveTo) &&
			d.EffectiveTo.After(effectiveFrom) &&
			(correlationID == "" || d.CorrelationID != correlationID) {
			return domain.ErrOverlapConflict
		}
	}
	return nil
}

// stubAuthZ grants everything except when delegatorDenied is set — that
// simulates the delegator lacking the authority being delegated, distinct
// from the caller's own authz check (which always succeeds here).
type stubAuthZ struct {
	delegatorDenied string // principal_id that should be denied
	// delegatedOnly holds every action only by delegation to them.
	delegatedOnly string
	// limitDenied makes every CheckAllowedAtLimit answer DENIED: the
	// delegator's own authority limit is below the delegated ceiling.
	limitDenied bool
	limitAsked  []string
}

func (a *stubAuthZ) CheckAllowedAtLimit(_ context.Context, principalID, _, _, amount, currency string) error {
	a.limitAsked = append(a.limitAsked, principalID+"@"+amount+" "+currency)
	if a.limitDenied {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

func (a *stubAuthZ) CheckHeldInOwnRight(ctx context.Context, principalID, entity, action string) error {
	if err := a.CheckAllowed(ctx, principalID, entity, action); err != nil {
		return err
	}
	if a.delegatedOnly != "" && principalID == a.delegatedOnly {
		return domain.ErrDelegatorAuthorityDelegated
	}
	return nil
}

func (a *stubAuthZ) CheckAllowed(_ context.Context, principalID, _, _ string) error {
	if a.delegatorDenied != "" && principalID == a.delegatorDenied {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// stubSoD always allows unless denied is set to a specific delegate|action
// combination. The key is "delegatePrincipalID|actionType".
type stubSoD struct {
	denied map[string]bool
}

func newStubSoD(deny ...string) *stubSoD {
	m := make(map[string]bool, len(deny))
	for _, d := range deny {
		m[d] = true
	}
	return &stubSoD{denied: m}
}

func (s *stubSoD) CheckConflict(_ context.Context, _, _, _, delegatePrincipalID, actionType string) error {
	key := delegatePrincipalID + "|" + actionType
	if s.denied[key] {
		return domain.ErrSODConflict
	}
	return nil
}

// ── router factory ─────────────────────────────────────────────────────────────

func newRouter(s *stubStore, authz *stubAuthZ, sod handler.SoDClient) chi.Router {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			req = req.WithContext(middleware.WithTenant(req.Context(), "tenant-abc"))
			next.ServeHTTP(w, req)
		})
	})
	// nil metrics: the handler's count* helpers tolerate it, and registering a
	// real Domain here would panic on the second test binary to call
	// prometheus.MustRegister with the same collector names.
	if sod == nil {
		// The handler fails closed without an SoD engine; tests that are not
		// about SoD get one that permits everything.
		sod = newStubSoD()
	}
	h := handler.New(s, authz, sod, zap.NewNop(), nil)
	handler.RegisterRoutes(r, h)
	return r
}

func doReq(r chi.Router, method, path string, body any, principalID string, ifMatch string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if principalID != "" {
		req.Header.Set("X-Principal-Id", principalID)
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}

func delegationBody(delegator, correlationID string, from, to time.Time) map[string]any {
	return map[string]any{
		"legal_entity_id":        "le-us",
		"delegator_principal_id": delegator,
		"delegate_principal_id":  "delegate-1",
		"action_type":            "PO_ISSUE",
		"effective_from":         from,
		"effective_to":           to,
		"correlation_id":         correlationID,
		"reason":                 "cover during leave",
	}
}

// ── CreateDelegation tests ─────────────────────────────────────────────────────

func TestCreateDelegation_MissingPrincipal(t *testing.T) {
	r := newRouter(newStubStore(), &stubAuthZ{}, nil)
	rr := doReq(r, http.MethodPost, "/v1/delegations/", delegationBody("delegator-1", uuid.NewString(), time.Now(), time.Now().Add(24*time.Hour)), "", "")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 got %d", rr.Code)
	}
}

func TestCreateDelegation_InvalidTimeWindow(t *testing.T) {
	r := newRouter(newStubStore(), &stubAuthZ{}, nil)
	now := time.Now()
	rr := doReq(r, http.MethodPost, "/v1/delegations/", delegationBody("delegator-1", uuid.NewString(), now, now), "caller-1", "")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 got %d", rr.Code)
	}
}

func TestCreateDelegation_DelegatorLacksAuthority(t *testing.T) {
	r := newRouter(newStubStore(), &stubAuthZ{delegatorDenied: "delegator-1"}, nil)
	rr := doReq(r, http.MethodPost, "/v1/delegations/", delegationBody("delegator-1", uuid.NewString(), time.Now(), time.Now().Add(24*time.Hour)), "caller-1", "")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 got %d: %s", rr.Code, rr.Body.String())
	}
}

// A delegator delegating their own authority: the act is the approval.
func TestCreateDelegation_HappyPath(t *testing.T) {
	store := newStubStore()
	r := newRouter(store, &stubAuthZ{}, nil)
	rr := doReq(r, http.MethodPost, "/v1/delegations/", delegationBody("delegator-1", uuid.NewString(), time.Now(), time.Now().Add(24*time.Hour)), "delegator-1", "")
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 got %d: %s", rr.Code, rr.Body.String())
	}
	var d domain.DelegationGrant
	_ = json.NewDecoder(rr.Body).Decode(&d)
	if d.Status != domain.DelegationStatusActive {
		t.Errorf("expected ACTIVE got %q", d.Status)
	}
	if n := store.countEvents(events.EventDelegated); n != 1 {
		t.Errorf("expected 1 authority.delegated event, got %d", n)
	}
	if d.ApprovalMethod == nil || *d.ApprovalMethod != domain.ApprovalDelegatorSelf {
		t.Errorf("approval must be recorded as the delegator's own, got %v", d.ApprovalMethod)
	}
}

// On someone else's behalf the grant is only PROPOSED: it confers nothing and
// tells nobody downstream until it is approved.
func TestCreateDelegation_OnBehalfIsProposed(t *testing.T) {
	store := newStubStore()
	r := newRouter(store, &stubAuthZ{}, nil)
	rr := doReq(r, http.MethodPost, "/v1/delegations/", delegationBody("delegator-1", uuid.NewString(), time.Now(), time.Now().Add(24*time.Hour)), "caller-1", "")
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201 got %d: %s", rr.Code, rr.Body.String())
	}
	var d domain.DelegationGrant
	_ = json.NewDecoder(rr.Body).Decode(&d)
	if d.Status != domain.DelegationStatusProposed || d.ApprovedByPrincipalID != nil {
		t.Errorf("expected an unapproved PROPOSED grant, got %q approved_by=%v", d.Status, d.ApprovedByPrincipalID)
	}
	if n := store.countEvents(events.EventDelegated); n != 0 {
		t.Errorf("a proposal must not publish authority.delegated, got %d", n)
	}
}

func TestCreateDelegation_IdempotentReplay(t *testing.T) {
	correlationID := uuid.NewString()
	r := newRouter(newStubStore(), &stubAuthZ{}, nil)

	rr1 := doReq(r, http.MethodPost, "/v1/delegations/", delegationBody("delegator-1", correlationID, time.Now(), time.Now().Add(24*time.Hour)), "caller-1", "")
	var d1 domain.DelegationGrant
	_ = json.NewDecoder(rr1.Body).Decode(&d1)

	rr2 := doReq(r, http.MethodPost, "/v1/delegations/", delegationBody("delegator-1", correlationID, time.Now(), time.Now().Add(24*time.Hour)), "caller-1", "")
	var d2 domain.DelegationGrant
	_ = json.NewDecoder(rr2.Body).Decode(&d2)

	if d2.DelegationID != d1.DelegationID {
		t.Fatalf("retried create resolved to a different delegation_id (%s) than the original (%s)", d2.DelegationID, d1.DelegationID)
	}
}

// ── revoke tests ─────────────────────────────────────────────────────────────

// createActiveDelegation has the delegator delegate their own authority,
// which is the one path that is ACTIVE at once.
func createActiveDelegation(t *testing.T, r chi.Router) domain.DelegationGrant {
	rr := doReq(r, http.MethodPost, "/v1/delegations/", delegationBody("delegator-1", uuid.NewString(), time.Now(), time.Now().Add(24*time.Hour)), "delegator-1", "")
	if rr.Code != http.StatusCreated {
		t.Fatalf("delegation setup failed: %d %s", rr.Code, rr.Body.String())
	}
	var d domain.DelegationGrant
	_ = json.NewDecoder(rr.Body).Decode(&d)
	return d
}

// seedLapsed puts an ACTIVE grant whose window has already ended straight into
// the store — the API no longer accepts one, but a grant made in-window and
// never read since is exactly this.
func seedLapsed(s *stubStore, delegator string) domain.DelegationGrant {
	past := time.Now().Add(-48 * time.Hour)
	d := domain.DelegationGrant{DelegationID: uuid.NewString(), TenantID: "tenant-abc", LegalEntityID: "le-us",
		DelegatorPrincipalID: delegator, DelegatePrincipalID: "delegate-1", ActionType: "PO_ISSUE",
		EffectiveFrom: past, EffectiveTo: past.Add(time.Hour), Status: domain.DelegationStatusActive,
		CreatedByPrincipalID: delegator, CorrelationID: uuid.NewString(), CreatedAt: past, UpdatedAt: past, Version: 1}
	cp := d
	s.byID[d.DelegationID] = &cp
	s.byCorrelation[d.CorrelationID] = &cp
	return d
}

// revokeReq revokes with the version the caller read and a reason, as every
// protected change now must.
func revokeReq(r chi.Router, id string, version int64, caller string) *httptest.ResponseRecorder {
	return doReq(r, http.MethodPost, fmt.Sprintf("/v1/delegations/%s/revoke", id),
		map[string]any{"reason": "no longer needed"}, caller, fmt.Sprintf(`"v%d"`, version))
}

func TestRevokeDelegation_HappyPath(t *testing.T) {
	store := newStubStore()
	r := newRouter(store, &stubAuthZ{}, nil)
	d := createActiveDelegation(t, r)

	rr := revokeReq(r, d.DelegationID, d.Version, "admin-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d: %s", rr.Code, rr.Body.String())
	}
	var updated domain.DelegationGrant
	_ = json.NewDecoder(rr.Body).Decode(&updated)
	if updated.Status != domain.DelegationStatusRevoked {
		t.Errorf("expected REVOKED got %q", updated.Status)
	}
	if updated.RevocationReason == nil || *updated.RevocationReason != "no longer needed" {
		t.Errorf("the revocation reason is evidence and must be recorded, got %v", updated.RevocationReason)
	}
	if n := store.countEvents(events.EventRevoked); n != 1 {
		t.Errorf("expected 1 authority.revoked event, got %d", n)
	}
}

func TestRevokeDelegation_AlreadyRevoked(t *testing.T) {
	r := newRouter(newStubStore(), &stubAuthZ{}, nil)
	d := createActiveDelegation(t, r)
	_ = revokeReq(r, d.DelegationID, d.Version, "admin-1")

	rr := revokeReq(r, d.DelegationID, d.Version+1, "admin-1")
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 got %d: %s", rr.Code, rr.Body.String())
	}
}

// ── lazy expiry tests ──────────────────────────────────────────────────────────

func TestListDelegations_LazilyExpiresDueGrants(t *testing.T) {
	store := newStubStore()
	r := newRouter(store, &stubAuthZ{}, nil)
	d := seedLapsed(store, "caller-1")

	listRR := doReq(r, http.MethodGet, "/v1/delegations/", nil, "caller-1", "")
	if listRR.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d", listRR.Code)
	}
	if store.countEvents(events.EventExpired) != 1 {
		t.Errorf("expected 1 authority.expired event from the lazy sweep, got %d", store.countEvents(events.EventExpired))
	}

	getRR := doReq(r, http.MethodGet, "/v1/delegations/"+d.DelegationID, nil, "caller-1", "")
	var fetched domain.DelegationGrant
	_ = json.NewDecoder(getRR.Body).Decode(&fetched)
	if fetched.Status != domain.DelegationStatusExpired {
		t.Errorf("expected EXPIRED got %q", fetched.Status)
	}
}
