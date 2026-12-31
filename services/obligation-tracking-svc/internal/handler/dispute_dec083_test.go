package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/containment"
	"zoiko.io/obligation-tracking-svc/internal/domain"
)

func doKey(h *Handler, path, key string, body any) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := as(buildRequest(http.MethodPost, path, body), "p1")
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	extRouter(h).ServeHTTP(w, r)
	return w
}

// D4: the urgent escalation asks its own action (not the ordinary escalate action), needs a reason, and an unauthorised caller
// never reaches the store. The ordinary escalate route is unchanged.
func TestUrgentEscalation_OwnActionAndMandatoryReason(t *testing.T) {
	path := "/v1/obligation-disputes/dsp-1/escalate-urgent"
	g := &grantAuthz{grants: map[string]bool{"p1|le-1|OBLIGATION_DISPUTE_ESCALATE_URGENT": true}}
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	h.authz = g
	if w := do(h, http.MethodPost, path, map[string]any{"escalation_reason": " "}); w.Code != http.StatusBadRequest || codeOf(t, w) != domain.ReasonUrgentEscalationReasonRequired {
		t.Fatalf("no reason: %d %s", w.Code, w.Body.String())
	}
	if f.urgent != 0 {
		t.Fatal("an invalid urgent escalation reached the store")
	}
	if w := do(h, http.MethodPost, path, map[string]any{"escalation_reason": "regulator deadline in 2h"}); w.Code != http.StatusOK || f.urgent != 1 {
		t.Fatalf("urgent: %d %s urgent=%d", w.Code, w.Body.String(), f.urgent)
	}
	if len(g.asked) != 1 || g.asked[0] != "p1|le-1|OBLIGATION_DISPUTE_ESCALATE_URGENT" {
		t.Fatalf("authorization questions = %v", g.asked)
	}
	// holding the ordinary escalate action is not enough
	g2 := &grantAuthz{grants: map[string]bool{"p1|le-1|OBLIGATION_DISPUTE_ESCALATE": true, "p1|le-1|OBLIGATION_DISPUTE_REVIEW": true, "p1|le-1|OBLIGATION_DISPUTE_RESOLVE": true}}
	f2 := &fakeDisputes{}
	h2 := newTestHandler().WithDisputes(f2)
	h2.authz = g2
	if w := do(h2, http.MethodPost, path, map[string]any{"escalation_reason": "urgent"}); w.Code != http.StatusForbidden || f2.urgent != 0 {
		t.Fatalf("ordinary escalate grant must not allow the urgent route: %d urgent=%d", w.Code, f2.urgent)
	}
	// the ordinary route still asks the ordinary action
	if w := do(h2, http.MethodPost, "/v1/obligation-disputes/dsp-1/escalate", map[string]any{"escalation_reason": "r"}); w.Code != http.StatusOK {
		t.Fatalf("ordinary escalate: %d %s", w.Code, w.Body.String())
	}
}

// D5: the fulfilment command needs its own action, an evidence reference, an Idempotency-Key and (store) expected_version.
func TestRemedyFulfilment_Requirements(t *testing.T) {
	path := "/v1/obligation-disputes/dsp-1/remedy-fulfilments"
	g := &grantAuthz{grants: map[string]bool{"p1|le-1|OBLIGATION_DISPUTE_REMEDY_FULFIL": true}}
	f := &fakeDisputes{}
	h := newTestHandler().WithDisputes(f)
	h.authz = g
	good := map[string]any{"remedy_ref": "rem-1", "evidence_ref": "v://proof-1", "expected_version": 3}
	if w := doKey(h, path, "", good); w.Code != http.StatusBadRequest || codeOf(t, w) != "idempotency_key_required" {
		t.Fatalf("no idempotency key: %d %s", w.Code, w.Body.String())
	}
	if w := doKey(h, path, "k1", map[string]any{"remedy_ref": "rem-1", "expected_version": 3}); w.Code != http.StatusBadRequest || codeOf(t, w) != domain.ReasonFulfilmentEvidenceRequired {
		t.Fatalf("no evidence: %d %s", w.Code, w.Body.String())
	}
	if w := doKey(h, path, "k1", map[string]any{"evidence_ref": "v://x", "expected_version": 3}); w.Code != http.StatusBadRequest || codeOf(t, w) != domain.ReasonRemedyRefRequired {
		t.Fatalf("no remedy ref: %d %s", w.Code, w.Body.String())
	}
	if f.lastFulfilment.RemedyRef != "" {
		t.Fatal("an invalid fulfilment reached the store")
	}
	w := doKey(h, path, "k1", good)
	if w.Code != http.StatusCreated {
		t.Fatalf("record: %d %s", w.Code, w.Body.String())
	}
	if m := bodyMap(t, w); m["evidence_verification"] != "UNVERIFIED" {
		t.Fatalf("evidence must enter UNVERIFIED: %v", m)
	}
	if f.lastFulfilment.IdempotencyKey != "k1" {
		t.Fatalf("idempotency key not passed: %+v", f.lastFulfilment)
	}
	f.fulfilReplay = true
	if w := doKey(h, path, "k1", good); w.Code != http.StatusOK {
		t.Fatalf("replay: %d", w.Code)
	}
	// store-side refusals map to stable codes
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrExpectedVersionRequired, http.StatusPreconditionRequired, "expected_version_required"},
		{domain.ErrRemedyNotOrdered, http.StatusUnprocessableEntity, "remedy_not_ordered"},
		{domain.ErrDisputeNotDecided, http.StatusConflict, "dispute_not_decided"},
		{domain.ErrIdempotencyKeyReused, http.StatusConflict, "idempotency_key_reuse"},
		{domain.VersionConflict{Current: 9}, http.StatusConflict, "version_conflict"},
	} {
		f.fulfilErr = tc.err
		if w := doKey(h, path, "k2", good); w.Code != tc.status || codeOf(t, w) != tc.code {
			t.Fatalf("%v: %d %s", tc.err, w.Code, w.Body.String())
		}
	}
	// without the fulfil action nothing is recorded
	h2 := newTestHandler().WithDisputes(&fakeDisputes{})
	h2.authz = &grantAuthz{grants: map[string]bool{"p1|le-1|OBLIGATION_DISPUTE_RESOLVE": true, "p1|le-1|OBLIGATION_DISPUTE_SUCCESSOR_RECORD": true}}
	if w := doKey(h2, path, "k3", good); w.Code != http.StatusForbidden {
		t.Fatalf("unauthorised: %d", w.Code)
	}
}

// D12: withdrawal (and so the decision on a queued withdrawal review) is lawful mitigation and stays ungated by containment;
// so do the urgent escalation and the recording of a fulfilment (a result that arrives from outside). None of them even asks
// the guard; only resolve and successor decisions are the stoppable class.
func TestContainment_DoesNotGateWithdrawalReviewUrgentEscalationOrFulfilment(t *testing.T) {
	g := &scopedGuard{entity: "le-1", class: containment.ClassDisputeFinalization}
	h, f := containedHandler(g)
	base := "/v1/obligation-disputes/dsp-1"
	for name, p := range map[string]struct {
		path string
		body any
	}{
		"withdraw":          {"/withdraw", map[string]any{"withdrawal_reason": "settled"}},
		"approve review":    {"/withdrawal-reviews/wrv-1/approve", map[string]any{"note": "n"}},
		"decline review":    {"/withdrawal-reviews/wrv-1/decline", map[string]any{"note": "n"}},
		"urgent escalation": {"/escalate-urgent", map[string]any{"escalation_reason": "lawful deadline"}},
		"fulfilment":        {"/remedy-fulfilments", map[string]any{"remedy_ref": "r", "evidence_ref": "e", "expected_version": 1}},
	} {
		w := doKey(h, base+p.path, "k-"+name, p.body)
		if w.Code == http.StatusLocked || w.Code == http.StatusServiceUnavailable {
			t.Errorf("%s was gated by containment: %d %s", name, w.Code, w.Body.String())
		}
	}
	if len(g.asked) != 0 {
		t.Fatalf("the containment guard was asked by an ungated command: %v", g.asked)
	}
	if f.ran["withdraw"] != 1 || f.urgent != 1 || f.approved != 1 || f.declined != 1 || f.lastFulfilment.RemedyRef != "r" {
		t.Fatalf("not everything ran: withdraw=%d urgent=%d approved=%d declined=%d", f.ran["withdraw"], f.urgent, f.approved, f.declined)
	}
}
