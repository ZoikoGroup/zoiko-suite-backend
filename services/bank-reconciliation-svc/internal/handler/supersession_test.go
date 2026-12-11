package handler_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/close"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// BR-17h, CTO directive D3: the governed supersession routes.

type stubSupersession struct {
	req          domain.SupersessionRequest
	err          error
	executeCalls int
	grantSeen    string
	reasonSeen   string
	basisSeen    domain.SupersessionBasis
	requestErr   error
	decisionSeen map[string]string
	successorOf  *domain.SupersessionRequest
	reviews      []domain.ReviewRequirement
}

func newStubSupersession(status domain.SupersessionStatus) *stubSupersession {
	by := "approver-1"
	return &stubSupersession{req: domain.SupersessionRequest{
		RequestID: "req-1", RunID: "run-1", Status: status, RequestedBy: "requester-1",
		OriginalCertifier: "certifier-1", DecidedBy: &by, Version: 2,
	}}
}

func (s *stubSupersession) RequestSupersession(ctx context.Context, _, _, _, reason, _ string) (*domain.SupersessionRequest, error) {
	s.reasonSeen = reason
	s.basisSeen = domain.SupersessionBasisFrom(ctx)
	if s.requestErr != nil {
		return nil, s.requestErr
	}
	return &s.req, s.err
}
func (s *stubSupersession) seeDecision(ctx context.Context, op string) {
	if d, ok := domain.AuthorityDecisionFrom(ctx); ok {
		if s.decisionSeen == nil {
			s.decisionSeen = map[string]string{}
		}
		s.decisionSeen[op] = d.DecisionID
	}
}
func (s *stubSupersession) DecideSupersession(ctx context.Context, _, _, _ string, _ bool, _, _ string) (*domain.SupersessionRequest, error) {
	s.seeDecision(ctx, "decide")
	return &s.req, s.err
}
func (s *stubSupersession) CancelSupersession(_ context.Context, _, _, _, _, _ string) (*domain.SupersessionRequest, error) {
	return &s.req, s.err
}
func (s *stubSupersession) ExecuteSupersession(ctx context.Context, _, _, _, ref, _ string) (*domain.ExecuteSupersessionResult, error) {
	s.seeDecision(ctx, "execute")
	s.executeCalls++
	s.grantSeen = ref
	if s.err != nil {
		return nil, s.err
	}
	return &domain.ExecuteSupersessionResult{Request: &s.req, SuccessorRun: &domain.ReconciliationRun{RunID: "run-2", Version: 1}}, nil
}
func (s *stubSupersession) GovernedSuccessorOf(_ context.Context, _, _ string) (*domain.SupersessionRequest, error) {
	return s.successorOf, s.err
}
func (s *stubSupersession) ListReviewRequirements(_ context.Context, _, _ string) ([]domain.ReviewRequirement, error) {
	return s.reviews, s.err
}
func (s *stubSupersession) ResolveReviewRequirement(_ context.Context, _, _, id, principalID, note string) (*domain.ReviewRequirement, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &domain.ReviewRequirement{RequirementID: id, Status: "RESOLVED", ResolvedBy: &principalID, ResolutionNote: &note}, nil
}
func (s *stubSupersession) GetSupersession(_ context.Context, _, _ string) (*domain.SupersessionRequest, error) {
	return &s.req, nil
}
func (s *stubSupersession) ListSupersessions(_ context.Context, _, _ string) ([]domain.SupersessionRequest, error) {
	return []domain.SupersessionRequest{s.req}, nil
}

type stubPeriodAuth struct {
	err   error
	calls int
	scope domain.PeriodAuthorizationScope
}

func (a *stubPeriodAuth) Consume(_ context.Context, scope domain.PeriodAuthorizationScope) (domain.PeriodAuthorization, error) {
	a.calls++
	a.scope = scope
	if a.err != nil {
		return domain.PeriodAuthorization{}, a.err
	}
	return domain.PeriodAuthorization{Reference: "grant-9"}, nil
}

func supersessionRouter(sup handler.SupersessionStore, auth domain.PeriodAuthorizer) chi.Router {
	return supersessionRouterAuthz(sup, auth, &stubAuthZ{})
}

func supersessionRouterAuthz(sup handler.SupersessionStore, auth domain.PeriodAuthorizer, az handler.AuthZClient) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(newStubStore(), az, &stubLedger{}, nil, close.Client(&stubClose{}), zap.NewNop()).
		WithBookSource(&stubBook{}).WithAccountRegistry(&stubRegistry{})
	if sup != nil {
		h.WithGovernedSupersession(sup, auth)
	}
	handler.RegisterRoutes(r, h)
	return r
}

const supBase = "/v1/reconciliation-runs/run-1/supersession-requests"

func TestSupersession_OffByDefault(t *testing.T) {
	r := supersessionRouter(nil, nil)
	rec := doRequest(r, http.MethodPost, supBase, map[string]string{"reason": "x"}, "requester-1")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "governed_supersession_not_enabled") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSupersession_RequestNeedsAReason(t *testing.T) {
	sup := newStubSupersession(domain.SupersessionRequested)
	r := supersessionRouter(sup, nil)
	if rec := doRequest(r, http.MethodPost, supBase, map[string]string{"reason": ""}, "requester-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty reason: got %d", rec.Code)
	}
	rec := doRequest(r, http.MethodPost, supBase, map[string]string{"reason": "late bank file"}, "requester-1")
	if rec.Code != http.StatusCreated || rec.Header().Get("ETag") != `"2"` || sup.reasonSeen != "late bank file" {
		t.Fatalf("got %d etag=%q: %s", rec.Code, rec.Header().Get("ETag"), rec.Body.String())
	}
}

func TestSupersession_DecisionValidationAndRefusals(t *testing.T) {
	sup := newStubSupersession(domain.SupersessionRequested)
	r := supersessionRouter(sup, nil)
	path := supBase + "/req-1/decision"
	if rec := doRequest(r, http.MethodPost, path, map[string]string{"decision": "MAYBE"}, "approver-1"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad decision: got %d", rec.Code)
	}
	if rec := doRequest(r, http.MethodPost, path, map[string]string{"decision": "REJECT"}, "approver-1"); rec.Code != http.StatusBadRequest {
		t.Errorf("reject without a note: got %d", rec.Code)
	}
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrSupersessionSeparationOfDuties, http.StatusForbidden, "separation_of_duties"},
		{domain.ErrSupersessionInvalidState, http.StatusConflict, "supersession_invalid_state"},
		{domain.ErrStaleVersion, http.StatusPreconditionFailed, "stale_version"},
	}
	for _, c := range cases {
		sup.err = c.err
		rec := doRequest(r, http.MethodPost, path, map[string]string{"decision": "APPROVE"}, "approver-1")
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.code) {
			t.Errorf("%v: got %d %s", c.err, rec.Code, rec.Body.String())
		}
	}
}

func TestSupersession_RequestOfAnotherRunIsNotFound(t *testing.T) {
	sup := newStubSupersession(domain.SupersessionApproved)
	sup.req.RunID = "run-other"
	r := supersessionRouter(sup, &stubPeriodAuth{})
	rec := doRequest(r, http.MethodPost, supBase+"/req-1/execute", nil, "requester-1")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d", rec.Code)
	}
}

// Execution fails closed at every step before the transaction, and never reaches the store.
func TestSupersession_ExecuteFailsClosed(t *testing.T) {
	path := supBase + "/req-1/execute"
	grantBody := map[string]string{"period_grant_id": "g-1"}

	// Not approved: no grant is burned.
	sup := newStubSupersession(domain.SupersessionRequested)
	auth := &stubPeriodAuth{}
	r := supersessionRouter(sup, auth)
	if rec := doRequest(r, http.MethodPost, path, nil, "requester-1"); rec.Code != http.StatusConflict || auth.calls != 0 {
		t.Errorf("not approved: got %d, grant calls %d", rec.Code, auth.calls)
	}

	// No authorizer configured (the close contract does not exist yet).
	sup = newStubSupersession(domain.SupersessionApproved)
	r = supersessionRouter(sup, nil)
	rec := doRequest(r, http.MethodPost, path, grantBody, "requester-1")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "period_authorization_unavailable") || sup.executeCalls != 0 {
		t.Errorf("no authorizer: got %d %s, store calls %d", rec.Code, rec.Body.String(), sup.executeCalls)
	}

	// The close service is down or errors: still 503, nothing written.
	sup = newStubSupersession(domain.SupersessionApproved)
	r = supersessionRouter(sup, &stubPeriodAuth{err: errors.New("connection refused")})
	rec = doRequest(r, http.MethodPost, path, grantBody, "requester-1")
	if rec.Code != http.StatusServiceUnavailable || sup.executeCalls != 0 {
		t.Errorf("close outage: got %d, store calls %d", rec.Code, sup.executeCalls)
	}

	// The close service refuses: 403.
	sup = newStubSupersession(domain.SupersessionApproved)
	r = supersessionRouter(sup, &stubPeriodAuth{err: domain.ErrPeriodAuthorizationDenied})
	rec = doRequest(r, http.MethodPost, path, grantBody, "requester-1")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "period_authorization_denied") || sup.executeCalls != 0 {
		t.Errorf("denied: got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSupersession_ExecuteSendsTheScopedGrantToTheStore(t *testing.T) {
	sup := newStubSupersession(domain.SupersessionApproved)
	auth := &stubPeriodAuth{}
	r := supersessionRouter(sup, auth)
	rec := doRequest(r, http.MethodPost, supBase+"/req-1/execute", map[string]string{"period_grant_id": "g-1"}, "requester-1")
	if rec.Code != http.StatusCreated || sup.grantSeen != "grant-9" || sup.executeCalls != 1 {
		t.Fatalf("got %d: %s (grant %q)", rec.Code, rec.Body.String(), sup.grantSeen)
	}
	s := auth.scope
	if s.RunID != "run-1" || s.RequestID != "req-1" || s.RequestedBy != "requester-1" || s.ApprovedBy != "approver-1" ||
		s.LegalEntityID != "e1" || s.StatementDate == "" || s.GrantID != "g-1" {
		t.Errorf("the grant must be scoped to the run, request and both principals: %+v", s)
	}
}

func TestReperform_CertifiedRunRefusedWhenGoverned(t *testing.T) {
	s := newStubStore()
	s.reperformErr = domain.ErrSupersedeRequiresGovernance
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/reperform", nil, "p1")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "supersession_requires_governed_request") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSupersession_ExecuteNeedsTheGrantId(t *testing.T) {
	sup := newStubSupersession(domain.SupersessionApproved)
	auth := &stubPeriodAuth{}
	r := supersessionRouter(sup, auth)
	rec := doRequest(r, http.MethodPost, supBase+"/req-1/execute", nil, "requester-1")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "period_grant_id_required") || auth.calls != 0 || sup.executeCalls != 0 {
		t.Fatalf("got %d %s, grant calls %d", rec.Code, rec.Body.String(), auth.calls)
	}
}

// BR-17j: approve and execute carry the PDP decision to the store; an unknown obligation is refused first.
func TestSupersession_MaterialActionsCarryThePDPDecision(t *testing.T) {
	sup := newStubSupersession(domain.SupersessionApproved)
	az := &deciderAuthz{dec: domain.AuthorityDecision{DecisionID: "dec-77"}}
	r := supersessionRouterAuthz(sup, &stubPeriodAuth{}, az)
	if rec := doRequest(r, http.MethodPost, supBase+"/req-1/decision", map[string]string{"decision": "APPROVE"}, "approver-1"); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(r, http.MethodPost, supBase+"/req-1/execute", map[string]string{"period_grant_id": "g-1"}, "executor-1"); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("execute: %d %s", rec.Code, rec.Body.String())
	}
	if sup.decisionSeen["decide"] != "dec-77" || sup.decisionSeen["execute"] != "dec-77" {
		t.Fatalf("store did not receive the decision: %v", sup.decisionSeen)
	}

	az.dec.Obligations = []string{"SOMETHING_NEW"}
	sup2 := newStubSupersession(domain.SupersessionRequested)
	r2 := supersessionRouterAuthz(sup2, &stubPeriodAuth{}, az)
	rec := doRequest(r2, http.MethodPost, supBase+"/req-1/decision", map[string]string{"decision": "APPROVE"}, "approver-1")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "unmet_authorization_obligation") || sup2.decisionSeen != nil {
		t.Fatalf("unknown obligation: %d %s seen=%v", rec.Code, rec.Body.String(), sup2.decisionSeen)
	}
}

// CTO directive D3.4: the review requirements a supersession raised, and their independent resolution.
func TestReviewRequirements_ListAndResolve(t *testing.T) {
	sup := newStubSupersession(domain.SupersessionExecuted)
	sup.reviews = []domain.ReviewRequirement{{RequirementID: "rq-1", RunID: "run-1", Status: "OPEN"}}
	r := supersessionRouter(sup, nil)
	rec := doRequest(r, http.MethodGet, "/v1/reconciliation-runs/run-1/review-requirements", nil, "viewer-1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "rq-1") {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	empty := newStubSupersession(domain.SupersessionExecuted)
	rec = doRequest(supersessionRouter(empty, nil), http.MethodGet, "/v1/reconciliation-runs/run-1/review-requirements", nil, "viewer-1")
	if !strings.Contains(rec.Body.String(), `"review_requirements":[]`) {
		t.Fatalf("an empty list is [], not null: %s", rec.Body.String())
	}

	path := "/v1/reconciliation-runs/run-1/review-requirements/rq-1/resolve"
	if rec := doRequest(r, http.MethodPost, path, map[string]string{"note": "re-checked"}, "reviewer-1"); rec.Code != http.StatusOK {
		t.Fatalf("resolve: %d %s", rec.Code, rec.Body.String())
	}
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrReviewResolverNotIndependent, http.StatusForbidden, "separation_of_duties"},
		{domain.ErrReviewRequirementResolved, http.StatusConflict, "review_requirement_resolved"},
		{domain.ErrReviewRequirementNotFound, http.StatusNotFound, "review_requirement_not_found"},
		{domain.ErrReviewNoteRequired, http.StatusBadRequest, "resolution_note_required"},
	}
	for _, c := range cases {
		sup.err = c.err
		rec := doRequest(r, http.MethodPost, path, map[string]string{"note": "x"}, "reviewer-1")
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.code) {
			t.Errorf("%v: %d %s", c.err, rec.Code, rec.Body.String())
		}
	}
}

func TestReviewRequirements_OffByDefault(t *testing.T) {
	r := supersessionRouter(nil, nil)
	if rec := doRequest(r, http.MethodGet, "/v1/reconciliation-runs/run-1/review-requirements", nil, "p"); rec.Code != http.StatusNotFound {
		t.Fatalf("got %d", rec.Code)
	}
}

// D3.5: with the governed supersession on, a state-changing reperformance of a run that is not CERTIFIED needs authoritative
// open-period validation, failing closed. With it off the route behaves as before.
func TestReperform_PeriodValidationWhenGoverned(t *testing.T) {
	build := func(closeErr error, governed bool) chi.Router {
		r := chi.NewRouter()
		r.Use(svcmiddleware.TenantContext())
		h := handler.New(newStubStore(), &stubAuthZ{}, &stubLedger{}, nil, close.Client(&stubClose{err: closeErr}), zap.NewNop()).
			WithBookSource(&stubBook{}).WithAccountRegistry(&stubRegistry{})
		if governed {
			h.WithGovernedSupersession(newStubSupersession(domain.SupersessionRequested), nil)
		}
		handler.RegisterRoutes(r, h)
		return r
	}
	const path = "/v1/reconciliation-runs/run-1/reperform"
	if rec := doRequest(build(domain.ErrPeriodLocked, true), http.MethodPost, path, nil, "p-1"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "period_locked") {
		t.Fatalf("locked period: got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(build(domain.ErrCloseServiceUnavailable, true), http.MethodPost, path, nil, "p-1"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("close service down must fail closed: got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(build(nil, true), http.MethodPost, path, nil, "p-1"); rec.Code != http.StatusCreated {
		t.Fatalf("open period: got %d %s", rec.Code, rec.Body.String())
	}
	// not governed: unchanged behaviour, no period call
	if rec := doRequest(build(domain.ErrPeriodLocked, false), http.MethodPost, path, nil, "p-1"); rec.Code != http.StatusCreated {
		t.Fatalf("governed off must not add the check: got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSupersession_RequestCarriesExpectedFingerprintAndEvidence(t *testing.T) {
	sup := newStubSupersession(domain.SupersessionRequested)
	r := supersessionRouter(sup, nil)
	rec := doRequest(r, http.MethodPost, supBase, map[string]string{"reason": "late bank file", "expected_certificate_fingerprint": "ab", "evidence_id": "ev-9"}, "requester-1")
	if rec.Code != http.StatusCreated || sup.basisSeen.ExpectedFingerprint != "ab" || sup.basisSeen.EvidenceID != "ev-9" {
		t.Fatalf("got %d %s basis %+v", rec.Code, rec.Body.String(), sup.basisSeen)
	}
	sup.requestErr = domain.ErrSupersessionFingerprintMismatch
	rec = doRequest(r, http.MethodPost, supBase, map[string]string{"reason": "x", "expected_certificate_fingerprint": "zz"}, "requester-1")
	if rec.Code != http.StatusPreconditionFailed || !strings.Contains(rec.Body.String(), "certificate_fingerprint_mismatch") {
		t.Fatalf("mismatch: got %d %s", rec.Code, rec.Body.String())
	}
}
