package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// fakeQuarantine adds the reconciliation commands to the dispute double and records what reached the store.
type fakeQuarantine struct {
	*fakeDisputes
	err                          error
	proposed, approved, rejected int
	lastVersion                  int64
	lastPropose                  domain.ProposeQuarantineReconciliationRequest
}

func (f *fakeQuarantine) ListQuarantinedDisputes(_ context.Context, status string) ([]domain.QuarantinedDispute, error) {
	return []domain.QuarantinedDispute{{DisputeID: "dsp-1", ReconciliationStatus: "QUARANTINED", Reconciliations: []domain.QuarantineReconciliation{}}}, f.err
}
func (f *fakeQuarantine) ProposeQuarantineReconciliation(_ context.Context, _ string, r domain.ProposeQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.proposed++
	f.lastPropose = r
	return &domain.QuarantineReconciliation{ReconciliationID: "qrec-1", Status: domain.ReconciliationProposed, TargetState: r.TargetState, OutcomeCode: r.OutcomeCode}, nil
}
func (f *fakeQuarantine) ApproveQuarantineReconciliation(context.Context, string, string, domain.DecideQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.approved++
	return &domain.QuarantineReconciliation{ReconciliationID: "qrec-1", Status: domain.ReconciliationApproved}, nil
}
func (f *fakeQuarantine) RejectQuarantineReconciliation(context.Context, string, string, domain.DecideQuarantineReconciliationRequest) (*domain.QuarantineReconciliation, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.rejected++
	return &domain.QuarantineReconciliation{ReconciliationID: "qrec-1", Status: domain.ReconciliationRejected}, nil
}

func proposeBody(m func(b map[string]any)) map[string]any {
	b := map[string]any{"expected_version": 3, "target_state": "RESOLVED", "outcome_code": "SETTLED", "reason": "settlement signed", "evidence_refs": []string{"v://s"},
		"policy_version": "dp-2", "decision_date": "2026-12-10", "effective_date": "2026-12-20", "remedy_command_refs": []string{"cmd://settle/1"}}
	if m != nil {
		m(b)
	}
	return b
}

const qBase = "/v1/obligation-disputes/dsp-1/quarantine-reconciliations"

func TestQuarantine_RoutesUseTheirOwnActions_ProposeIsNotApprove(t *testing.T) {
	f := &fakeQuarantine{fakeDisputes: &fakeDisputes{}}
	h := newTestHandler().WithDisputes(f)
	rec := &recordingAuthz{}
	h.authz = rec
	if w := do(h, http.MethodPost, qBase, proposeBody(nil)); w.Code != http.StatusCreated {
		t.Fatalf("propose: %d — %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, qBase+"/qrec-1/approve", map[string]any{"expected_version": 3}); w.Code != http.StatusOK {
		t.Fatalf("approve: %d — %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, qBase+"/qrec-1/reject", map[string]any{"expected_version": 3, "note": "mapping unsupported by the evidence"}); w.Code != http.StatusOK {
		t.Fatalf("reject: %d — %s", w.Code, w.Body.String())
	}
	want := []string{"OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSE", "OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE", "OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE"}
	if strings.Join(rec.actions, ",") != strings.Join(want, ",") {
		t.Fatalf("authorised against %v, want %v", rec.actions, want)
	}
	if w := do(h, http.MethodGet, "/v1/obligation-dispute-quarantine", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"quarantined_disputes"`) {
		t.Fatalf("list: %d — %s", w.Code, w.Body.String())
	}
	if len(rec.actions) != 3 {
		t.Fatalf("the read asked for authorization %v; it is a principal-only read like the other dispute reads", rec.actions)
	}
}

func TestQuarantine_DeniedByDefault_NothingReachesTheStore(t *testing.T) {
	f := &fakeQuarantine{fakeDisputes: &fakeDisputes{}}
	h := newTestHandler().WithDisputes(f)
	h.authz = &stubAuthzClient{deny: true}
	for _, path := range []string{qBase, qBase + "/qrec-1/approve", qBase + "/qrec-1/reject"} {
		if w := do(h, http.MethodPost, path, map[string]any{"expected_version": 3, "note": "n", "target_state": "WITHDRAWN", "outcome_code": "WITHDRAWN", "reason": "r",
			"evidence_refs": []string{"v"}, "policy_version": "p", "decision_date": "2026-12-01", "effective_date": "2026-12-01"}); w.Code != http.StatusForbidden {
			t.Errorf("%s denied: %d, want 403", path, w.Code)
		}
	}
	if f.proposed+f.approved+f.rejected != 0 {
		t.Fatal("a denied command reached the store")
	}
}

func TestQuarantine_ExpectedVersionIsMandatory_428(t *testing.T) {
	f := &fakeQuarantine{fakeDisputes: &fakeDisputes{}}
	h := newTestHandler().WithDisputes(f)
	if w := do(h, http.MethodPost, qBase, proposeBody(func(b map[string]any) { delete(b, "expected_version") })); w.Code != http.StatusPreconditionRequired || !strings.Contains(w.Body.String(), "expected_version_required") {
		t.Fatalf("propose without version: %d — %s", w.Code, w.Body.String())
	}
	if w := do(h, http.MethodPost, qBase+"/qrec-1/approve", map[string]any{}); w.Code != http.StatusPreconditionRequired {
		t.Fatalf("approve without version: %d", w.Code)
	}
	if w := do(h, http.MethodPost, qBase+"/qrec-1/reject", map[string]any{"note": "n"}); w.Code != http.StatusPreconditionRequired {
		t.Fatalf("reject without version: %d", w.Code)
	}
	if w := do(h, http.MethodPost, qBase, proposeBody(func(b map[string]any) { b["expected_version"] = 0 })); w.Code != http.StatusBadRequest {
		t.Fatalf("version 0: %d, want 400", w.Code)
	}
	if f.proposed+f.approved+f.rejected != 0 {
		t.Fatal("a command without expected_version reached the store")
	}
	// the header works as well as the body
	r := as(buildRequest(http.MethodPost, qBase+"/qrec-1/approve", map[string]any{}), "p1")
	r.Header.Set("X-Expected-Version", "3")
	w := httptest.NewRecorder()
	extRouter(h).ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("header version: %d — %s", w.Code, w.Body.String())
	}
}

func TestQuarantine_FreeTextAndIncompleteMappingsRefused(t *testing.T) {
	f := &fakeQuarantine{fakeDisputes: &fakeDisputes{}}
	h := newTestHandler().WithDisputes(f)
	for name, m := range map[string]func(b map[string]any){
		"free-text outcome":       func(b map[string]any) { b["outcome_code"] = "agreed in principle" },
		"lower case":              func(b map[string]any) { b["outcome_code"] = "settled" },
		"free-text state":         func(b map[string]any) { b["target_state"] = "CLOSED" },
		"state OPEN":              func(b map[string]any) { b["target_state"] = "OPEN" },
		"RESOLVED with WITHDRAWN": func(b map[string]any) { b["outcome_code"] = "WITHDRAWN" },
		"WITHDRAWN with merits": func(b map[string]any) {
			b["target_state"] = "WITHDRAWN"
			delete(b, "remedy_command_refs")
		},
		"no remedy refs":       func(b map[string]any) { delete(b, "remedy_command_refs") },
		"no decision date":     func(b map[string]any) { delete(b, "decision_date") },
		"no effective date":    func(b map[string]any) { delete(b, "effective_date") },
		"no policy version":    func(b map[string]any) { delete(b, "policy_version") },
		"no reason":            func(b map[string]any) { delete(b, "reason") },
		"future decision":      func(b map[string]any) { b["decision_date"] = "2999-01-01" },
		"partial w/o items":    func(b map[string]any) { b["outcome_code"] = "PARTIALLY_UPHELD" },
		"items on non-partial": func(b map[string]any) { b["scope_items"] = []map[string]string{{"issue": "i", "reason": "r"}} },
		"withdrawal with remedy": func(b map[string]any) {
			b["target_state"], b["outcome_code"] = "WITHDRAWN", "WITHDRAWN"
		},
	} {
		if w := do(h, http.MethodPost, qBase, proposeBody(m)); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400 — %s", name, w.Code, w.Body.String())
		}
	}
	if w := do(h, http.MethodPost, qBase, proposeBody(func(b map[string]any) { delete(b, "evidence_refs") })); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("no evidence: %d, want 422", w.Code)
	}
	if w := do(h, http.MethodPost, qBase+"/qrec-1/reject", map[string]any{"expected_version": 3}); w.Code != http.StatusBadRequest {
		t.Errorf("reject without a note: %d, want 400", w.Code)
	}
	// every taxonomy mapping the legal model allows is accepted
	for _, c := range []struct{ state, outcome string }{{"RESOLVED", "UPHELD"}, {"RESOLVED", "REJECTED"}, {"RESOLVED", "PARTIALLY_UPHELD"}, {"RESOLVED", "SETTLED"}, {"WITHDRAWN", "WITHDRAWN"}} {
		w := do(h, http.MethodPost, qBase, proposeBody(func(b map[string]any) {
			b["target_state"], b["outcome_code"] = c.state, c.outcome
			switch c.outcome {
			case "REJECTED", "WITHDRAWN":
				delete(b, "remedy_command_refs")
			case "PARTIALLY_UPHELD":
				b["scope_items"] = []map[string]string{{"issue": "penalty", "reason": "on time"}}
			}
		}))
		if w.Code != http.StatusCreated {
			t.Errorf("%s/%s: %d — %s", c.state, c.outcome, w.Code, w.Body.String())
		}
	}
}

func TestQuarantine_ErrorMapping(t *testing.T) {
	f := &fakeQuarantine{fakeDisputes: &fakeDisputes{}}
	h := newTestHandler().WithDisputes(f)
	for err, want := range map[error]int{
		domain.VersionConflict{Current: 4}:         http.StatusConflict,
		domain.ErrQuarantineMakerChecker:           http.StatusForbidden,
		domain.ErrQuarantineProposerNotIndependent: http.StatusForbidden,
		domain.ErrDisputeNotQuarantined:            http.StatusConflict,
		domain.ErrQuarantineReconciliationPending:  http.StatusConflict,
		domain.ErrQuarantineReconciliationDecided:  http.StatusConflict,
		domain.ErrQuarantineReconciliationNotFound: http.StatusNotFound,
		domain.ErrDisputeNotFound:                  http.StatusNotFound,
	} {
		f.err = err
		w := do(h, http.MethodPost, qBase+"/qrec-1/approve", map[string]any{"expected_version": 3})
		if w.Code != want {
			t.Errorf("%v: %d, want %d", err, w.Code, want)
		}
		if _, isVC := err.(domain.VersionConflict); isVC && !strings.Contains(w.Body.String(), "version_conflict") {
			t.Errorf("stale version must answer version_conflict: %s", w.Body.String())
		}
	}
}

func TestQuarantine_RoutesAbsentWithoutTheStore(t *testing.T) {
	h := newTestHandler().WithDisputes(&fakeDisputes{})
	if w := do(h, http.MethodGet, "/v1/obligation-dispute-quarantine", nil); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("route registered without a reconciliation store: %d", w.Code)
	}
}
