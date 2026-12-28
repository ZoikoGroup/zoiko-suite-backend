package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

type fakeDisputes struct {
	raised       int
	lastRefs     []string
	resolveErr   error
	decideErr    error // returned by approve and decline of a withdrawal review when set
	lastVersion  int64
	lastWithdraw domain.WithdrawDisputeRequest

	// directive 083
	urgent, reviewsRequested, approved, declined int
	lastDecide                                   domain.DecideWithdrawalReviewRequest
	lastFulfilment                               domain.RecordRemedyFulfilmentRequest
	fulfilReplay                                 bool
	fulfilErr                                    error
}

func (f *fakeDisputes) RaiseDispute(_ context.Context, id string, r domain.RaiseDisputeRequest) (*domain.Dispute, error) {
	f.raised++
	f.lastRefs = r.EvidenceRefs
	return &domain.Dispute{DisputeID: "dsp-1", ObligationID: id, Status: domain.DisputeOpen}, nil
}
func (f *fakeDisputes) StartDisputeReview(context.Context, string, domain.StartDisputeReviewRequest) (*domain.Dispute, error) {
	return &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeInReview}, nil
}
func (f *fakeDisputes) EscalateDispute(context.Context, string, domain.EscalateDisputeRequest) (*domain.Dispute, error) {
	return &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeEscalated}, nil
}
func (f *fakeDisputes) ResolveDispute(context.Context, string, domain.ResolveDisputeRequest) (*domain.Dispute, error) {
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	return &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeResolved}, nil
}
func (f *fakeDisputes) WithdrawDispute(_ context.Context, _ string, r domain.WithdrawDisputeRequest) (*domain.Dispute, error) {
	f.lastWithdraw = r
	if domain.HoldCheckNeedsReview(r.LegalHoldCheck) {
		return nil, domain.ErrWithdrawalNeedsReview
	}
	return &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeWithdrawn}, nil
}
func (f *fakeDisputes) RecordDeadlineOverride(context.Context, string, domain.DeadlineOverrideRequest) (*domain.Dispute, error) {
	return &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeOpen}, nil
}
func (f *fakeDisputes) ReconcileDispute(context.Context, string, domain.ReconcileDisputeRequest) (*domain.Dispute, error) {
	return &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeOpen}, nil
}
func (f *fakeDisputes) RecordSuccessorDecision(_ context.Context, _ string, r domain.SuccessorDecisionRequest) (*domain.SuccessorDecision, error) {
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	return &domain.SuccessorDecision{SuccessorVersion: *r.SupersedesVersion + 1, SupersedesVersion: *r.SupersedesVersion, OutcomeCode: r.OutcomeCode}, nil
}
func (f *fakeDisputes) GetDispute(context.Context, string) (*domain.DisputeDetail, error) {
	return &domain.DisputeDetail{Dispute: domain.Dispute{DisputeID: "dsp-1", LegalEntityID: "le-1"}}, nil
}
func (f *fakeDisputes) ListDisputes(context.Context, string) ([]domain.Dispute, error) {
	return []domain.Dispute{}, nil
}

func resolveBody() domain.ResolveDisputeRequest {
	return domain.ResolveDisputeRequest{Resolution: "r", OutcomeCode: domain.OutcomeUpheld, PolicyVersion: "p1", EvidenceRefs: []string{"v"},
		DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15", RemedyCommandRefs: []string{"cmd://remedy/1"}}
}

func do(h *Handler, method, path string, body any) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	extRouter(h).ServeHTTP(w, as(buildRequest(method, path, body), "p1"))
	return w
}

func TestRaiseDispute_RequiresReasonAndEvidence_AndAuthorizes(t *testing.T) {
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	seedActive(h, "o1")
	if w := do(h, http.MethodPost, "/v1/obligations/o1/disputes", domain.RaiseDisputeRequest{Reason: "r"}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("no evidence: %d, want 422 — %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, "/v1/obligations/o1/disputes", domain.RaiseDisputeRequest{EvidenceRefs: []string{"v://1"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("no reason: %d, want 400", w.Code)
	}
	if f.raised != 0 {
		t.Fatal("an invalid dispute reached the store")
	}
	if w := do(h, http.MethodPost, "/v1/obligations/o1/disputes", domain.RaiseDisputeRequest{Reason: "r", EvidenceRefs: []string{" v://1 ", ""}}); w.Code != http.StatusCreated {
		t.Fatalf("valid: %d — %s", w.Code, w.Body.String())
	}
	if len(f.lastRefs) != 1 || f.lastRefs[0] != "v://1" {
		t.Fatalf("refs = %v, want trimmed single ref", f.lastRefs)
	}
	if w := do(h, http.MethodPost, "/v1/obligations/o1/disputes", domain.RaiseDisputeRequest{RaisedBy: "someone-else", Reason: "r", EvidenceRefs: []string{"v"}}); w.Code != http.StatusForbidden {
		t.Fatalf("actor mismatch: %d, want 403", w.Code)
	}
	h2 := newTestHandler().WithDisputes(&fakeDisputes{})
	h2.authz = &stubAuthzClient{deny: true}
	seedActive(h2, "o1")
	if w := do(h2, http.MethodPost, "/v1/obligations/o1/disputes", domain.RaiseDisputeRequest{Reason: "r", EvidenceRefs: []string{"v"}}); w.Code != http.StatusForbidden {
		t.Fatalf("denied: %d, want 403", w.Code)
	}
}

func TestDisputeCommands_MapErrorsAndRoutes(t *testing.T) {
	f := &fakeDisputes{}
	// a hold source that answers NOT_HELD, so the withdrawal completes (an unanswered source queues a review instead: B9)
	h := newTestHandler().WithDisputes(f).WithHoldChecker(&fakeHolds{answer: domain.HoldCheckNotHeld})
	base := "/v1/obligation-disputes/dsp-1"
	for _, c := range []struct {
		path string
		body any
	}{
		{"/start-review", domain.StartDisputeReviewRequest{}},
		{"/escalate", domain.EscalateDisputeRequest{EscalationReason: "r"}},
		{"/resolve", resolveBody()},
		{"/withdraw", domain.WithdrawDisputeRequest{WithdrawalReason: "r"}},
	} {
		if w := do(h, http.MethodPost, base+c.path, c.body); w.Code != http.StatusOK {
			t.Fatalf("%s: %d — %s", c.path, w.Code, w.Body.String())
		}
	}
	if w := do(h, http.MethodPost, base+"/resolve", domain.ResolveDisputeRequest{Resolution: "r", OutcomeCode: "UPHELD", PolicyVersion: "p1", DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15", RemedyCommandRefs: []string{"cmd://remedy/1"}}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("resolve without evidence: %d, want 422", w.Code)
	}
	if w := do(h, http.MethodPost, base+"/escalate", domain.EscalateDisputeRequest{}); w.Code != http.StatusBadRequest {
		t.Fatalf("escalate without reason: %d, want 400", w.Code)
	}
	for err, want := range map[error]int{
		domain.ErrDisputeSegregationOfDuties: http.StatusForbidden,
		domain.ErrDisputeWrongStatus:         http.StatusConflict,
		domain.VersionConflict{Current: 4}:   http.StatusConflict,
	} {
		f.resolveErr = err
		if w := do(h, http.MethodPost, base+"/resolve", resolveBody()); w.Code != want {
			t.Fatalf("%v: %d, want %d", err, w.Code, want)
		}
	}
	if w := do(h, http.MethodPost, base+"/resolve", map[string]any{"resolution": "r", "outcome_code": "UPHELD", "policy_version": "p1", "evidence_refs": []string{"v"}, "expected_version": 0, "decision_date": "2026-12-01", "effective_date": "2026-12-15", "remedy_command_refs": []string{"c"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("bad expected_version: %d, want 400", w.Code)
	}
	if w := do(h, http.MethodGet, base, nil); w.Code != http.StatusOK {
		t.Fatalf("get: %d", w.Code)
	}
}

func TestDisputeCommands_NewErrorsAndRoutes(t *testing.T) {
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	base := "/v1/obligation-disputes/dsp-1"
	if w := do(h, http.MethodPost, base+"/deadline-override", domain.DeadlineOverrideRequest{RevisedDueDate: "2027-01-31", AuthorityReference: "a", EvidenceRefs: []string{"v"}}); w.Code != http.StatusOK {
		t.Fatalf("deadline-override: %d — %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, base+"/deadline-override", domain.DeadlineOverrideRequest{RevisedDueDate: "2027-01-31", AuthorityReference: "a"}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("override without evidence: %d, want 422", w.Code)
	}
	if w := do(h, http.MethodPost, base+"/reconcile", domain.ReconcileDisputeRequest{Note: "n", EvidenceRefs: []string{"v"}}); w.Code != http.StatusOK {
		t.Fatalf("reconcile: %d — %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, base+"/resolve", map[string]any{"resolution": "r", "outcome_code": "NOPE", "policy_version": "p", "evidence_refs": []string{"v"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("bad outcome: %d, want 400", w.Code)
	}
	for err, want := range map[error]int{
		domain.DisputeBlocks{Command: "Waive", Scope: domain.ScopeObligation, CaseID: "dsp-1"}: http.StatusConflict,
		domain.ErrDisputeTargetClosed:        http.StatusConflict,
		domain.ErrDisputeNeedsReconciliation: http.StatusConflict,
		domain.ErrDisputeOverrideExists:      http.StatusConflict,
		domain.ErrDisputeResolutionScope:     http.StatusUnprocessableEntity,
	} {
		f.resolveErr = err
		w := do(h, http.MethodPost, base+"/resolve", resolveBody())
		if w.Code != want {
			t.Fatalf("%v: %d, want %d", err, w.Code, want)
		}
	}
	f.resolveErr = domain.DisputeBlocks{Command: "Waive", Scope: domain.ScopeObligation, CaseID: "dsp-1"}
	if w := do(h, http.MethodPost, base+"/resolve", resolveBody()); !strings.Contains(w.Body.String(), "dispute_blocks_command") {
		t.Fatalf("blocked command code missing: %s", w.Body.String())
	}
	f.resolveErr = nil
	req := as(buildRequest(http.MethodPost, base+"/resolve", resolveBody()), "p1")
	req.Header.Set("X-Expected-Obligation-Version", "zero")
	w := httptest.NewRecorder()
	extRouter(h).ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad X-Expected-Obligation-Version: %d, want 400", w.Code)
	}
}

func (f *fakeDisputes) EscalateDisputeUrgent(context.Context, string, domain.UrgentEscalateDisputeRequest) (*domain.Dispute, error) {
	f.urgent++
	return &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeEscalated, EscalationUrgent: true}, nil
}
func (f *fakeDisputes) RequestWithdrawalReview(_ context.Context, _ string, r domain.WithdrawDisputeRequest) (*domain.WithdrawalReview, *domain.Dispute, error) {
	f.reviewsRequested++
	f.lastWithdraw = r
	return &domain.WithdrawalReview{ReviewID: "wrv-1", DisputeID: "dsp-1", Status: domain.WithdrawalReviewPending, HoldCheckAtRequest: r.LegalHoldCheck},
		&domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeOpen}, nil
}
func (f *fakeDisputes) ApproveWithdrawalReview(_ context.Context, _, _ string, r domain.DecideWithdrawalReviewRequest) (*domain.WithdrawalReview, *domain.Dispute, error) {
	f.approved++
	f.lastDecide = r
	if f.decideErr != nil {
		return nil, nil, f.decideErr
	}
	return &domain.WithdrawalReview{ReviewID: "wrv-1", Status: domain.WithdrawalReviewApproved}, &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeWithdrawn}, nil
}
func (f *fakeDisputes) DeclineWithdrawalReview(_ context.Context, _, _ string, r domain.DecideWithdrawalReviewRequest) (*domain.WithdrawalReview, *domain.Dispute, error) {
	f.declined++
	f.lastDecide = r
	if f.decideErr != nil {
		return nil, nil, f.decideErr
	}
	return &domain.WithdrawalReview{ReviewID: "wrv-1", Status: domain.WithdrawalReviewDeclined}, &domain.Dispute{DisputeID: "dsp-1", Status: domain.DisputeOpen}, nil
}
func (f *fakeDisputes) RecordRemedyFulfilment(_ context.Context, _ string, r domain.RecordRemedyFulfilmentRequest) (*domain.RemedyFulfilment, bool, error) {
	f.lastFulfilment = r
	if f.fulfilErr != nil {
		return nil, false, f.fulfilErr
	}
	return &domain.RemedyFulfilment{FulfilmentID: "rfl-1", RemedyRef: r.RemedyRef, EvidenceRef: r.EvidenceRef, EvidenceVerification: domain.EvidenceUnverified}, f.fulfilReplay, nil
}
