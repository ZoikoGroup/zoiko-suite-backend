package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligation-tracking-svc/internal/containment"
	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/middleware"
)

// Round 2 Q13 for dispute finalization (resolve, successor decision).

// allowGuard is the "nothing is contained" guard the legacy tests use; production wires the PostgreSQL store.
type allowGuard struct{}

func (allowGuard) Check(context.Context, string, containment.CommandClass) error { return nil }

type scopedGuard struct {
	entity string
	class  containment.CommandClass
	err    error
	asked  []string
}

func (g *scopedGuard) Check(_ context.Context, entity string, class containment.CommandClass) error {
	g.asked = append(g.asked, entity+"/"+string(class))
	if g.err != nil {
		return g.err
	}
	if entity == g.entity && class == g.class {
		return &containment.ContainedError{SwitchID: "csw-1", Class: class, Purpose: "test"}
	}
	return nil
}

// entityDisputes places dsp-1 in le-1 and dsp-2 in le-2 and counts what actually ran.
type entityDisputes struct {
	fakeDisputes
	ran map[string]int
}

func (f *entityDisputes) GetDispute(_ context.Context, id string) (*domain.DisputeDetail, error) {
	le := "le-1"
	if id == "dsp-2" {
		le = "le-2"
	}
	return &domain.DisputeDetail{Dispute: domain.Dispute{DisputeID: id, LegalEntityID: le}}, nil
}
func (f *entityDisputes) ResolveDispute(c context.Context, id string, r domain.ResolveDisputeRequest) (*domain.Dispute, error) {
	f.ran["resolve"]++
	return f.fakeDisputes.ResolveDispute(c, id, r)
}
func (f *entityDisputes) RecordSuccessorDecision(c context.Context, id string, r domain.SuccessorDecisionRequest) (*domain.SuccessorDecision, error) {
	f.ran["successor"]++
	return f.fakeDisputes.RecordSuccessorDecision(c, id, r)
}
func (f *entityDisputes) WithdrawDispute(c context.Context, id string, r domain.WithdrawDisputeRequest) (*domain.Dispute, error) {
	f.ran["withdraw"]++
	return f.fakeDisputes.WithdrawDispute(c, id, r)
}
func (f *entityDisputes) StartDisputeReview(c context.Context, id string, r domain.StartDisputeReviewRequest) (*domain.Dispute, error) {
	f.ran["review"]++
	return f.fakeDisputes.StartDisputeReview(c, id, r)
}
func (f *entityDisputes) EscalateDispute(c context.Context, id string, r domain.EscalateDisputeRequest) (*domain.Dispute, error) {
	f.ran["escalate"]++
	return f.fakeDisputes.EscalateDispute(c, id, r)
}
func (f *entityDisputes) RecordDeadlineOverride(c context.Context, id string, r domain.DeadlineOverrideRequest) (*domain.Dispute, error) {
	f.ran["override"]++
	return f.fakeDisputes.RecordDeadlineOverride(c, id, r)
}
func (f *entityDisputes) ReconcileDispute(c context.Context, id string, r domain.ReconcileDisputeRequest) (*domain.Dispute, error) {
	f.ran["reconcile"]++
	return f.fakeDisputes.ReconcileDispute(c, id, r)
}

func codeOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	c, _ := m["code"].(string)
	return c
}

func newEntityDisputes() *entityDisputes { return &entityDisputes{ran: map[string]int{}} }

// containedHandler: guard g (nil leaves the handler with no guard at all, as a service started without one).
func containedHandler(g containment.Guard) (*Handler, *entityDisputes) {
	f := newEntityDisputes()
	h := newTestHandler().WithDisputes(f)
	h.guard = g
	return h, f
}

func TestContainment_NoGuardWired_RefusesFinalization_DefaultDeny(t *testing.T) {
	// a containment store with no database behind it, and no guard at all: both must refuse
	for name, g := range map[string]containment.Guard{"nil guard": nil, "store without database": (*containment.Store)(nil)} {
		h, f := containedHandler(g)
		for _, p := range []struct {
			path string
			body any
		}{{"/v1/obligation-disputes/dsp-1/resolve", resolveBody()}, {"/v1/obligation-disputes/dsp-1/successor-decisions", successorBody(0)}} {
			if w := do(h, http.MethodPost, p.path, p.body); w.Code != http.StatusServiceUnavailable || codeOf(t, w) != "containment_unavailable" {
				t.Fatalf("%s, %s: want 503 containment_unavailable, got %d %s", name, p.path, w.Code, w.Body.String())
			}
		}
		if f.ran["resolve"]+f.ran["successor"] != 0 {
			t.Fatalf("%s: a refused command ran", name)
		}
	}
}

func TestContainment_ConfigurationError_DeniesRatherThanAllows(t *testing.T) {
	h, f := containedHandler(&scopedGuard{err: containment.ErrUnavailable})
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", resolveBody()); w.Code != http.StatusServiceUnavailable || codeOf(t, w) != "containment_unavailable" || f.ran["resolve"] != 0 {
		t.Fatalf("guard error must deny: %d %s", w.Code, w.Body.String())
	}
	// an unexpected guard error (not the typed one) is a denial too
	h, f = containedHandler(&scopedGuard{err: errors.New("db down")})
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/successor-decisions", successorBody(0)); w.Code != http.StatusServiceUnavailable || f.ran["successor"] != 0 {
		t.Fatalf("unexpected guard error must deny: %d", w.Code)
	}
}

// The flag that exists in this service (OBLIGATION_REQUIRE_EVIDENCE) is about obligation completion; whatever its value,
// it neither opens nor closes the finalization gate.
func TestContainment_FlagOff_NeverBypassesTheGate(t *testing.T) {
	h, f := containedHandler(nil)
	h.WithRequireEvidence(false)
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", resolveBody()); w.Code != http.StatusServiceUnavailable || f.ran["resolve"] != 0 {
		t.Fatalf("flag off, no guard: %d %s", w.Code, w.Body.String())
	}
	h, f = containedHandler(&scopedGuard{entity: "le-1", class: containment.ClassDisputeFinalization})
	h.WithRequireEvidence(false)
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", resolveBody()); w.Code != http.StatusLocked || f.ran["resolve"] != 0 {
		t.Fatalf("flag off, contained: %d %s", w.Code, w.Body.String())
	}
}

func TestContainment_BlocksOnlyFinalizationOfItsEntity_ReadsMitigationAndReconciliationContinue(t *testing.T) {
	g := &scopedGuard{entity: "le-1", class: containment.ClassDisputeFinalization}
	h, f := containedHandler(g)
	seedActive(h, "o1")

	w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", resolveBody())
	if w.Code != http.StatusLocked || codeOf(t, w) != "containment_active" || f.ran["resolve"] != 0 {
		t.Fatalf("contained resolve: want 423 containment_active and nothing run, got %d %s", w.Code, w.Body.String())
	}
	w = do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/successor-decisions", successorBody(0))
	if w.Code != http.StatusLocked || codeOf(t, w) != "containment_active" || f.ran["successor"] != 0 {
		t.Fatalf("contained successor decision: want 423, got %d %s", w.Code, w.Body.String())
	}
	// another legal entity is untouched
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-2/resolve", resolveBody()); w.Code != http.StatusOK || f.ran["resolve"] != 1 {
		t.Fatalf("a switch on le-1 blocked le-2: %d %s", w.Code, w.Body.String())
	}
	// everything that is not finalization keeps working while contained
	for name, p := range map[string]struct {
		method, path string
		body         any
		want         string
	}{
		"start-review":      {http.MethodPost, "/v1/obligation-disputes/dsp-1/start-review", map[string]any{}, "review"},
		"escalate":          {http.MethodPost, "/v1/obligation-disputes/dsp-1/escalate", map[string]any{"escalation_reason": "needs counsel"}, "escalate"},
		"withdraw":          {http.MethodPost, "/v1/obligation-disputes/dsp-1/withdraw", map[string]any{"withdrawal_reason": "settled out of band"}, "withdraw"},
		"deadline-override": {http.MethodPost, "/v1/obligation-disputes/dsp-1/deadline-override", map[string]any{"revised_due_date": "2027-01-10", "authority_reference": "auth-1", "evidence_refs": []string{"v://1"}}, "override"},
		"reconcile":         {http.MethodPost, "/v1/obligation-disputes/dsp-1/reconcile", map[string]any{"note": "legacy case", "evidence_refs": []string{"v://1"}}, "reconcile"},
	} {
		w := do(h, p.method, p.path, p.body)
		if w.Code == http.StatusLocked || w.Code == http.StatusServiceUnavailable {
			t.Errorf("%s refused while contained: %d %s", name, w.Code, w.Body.String())
		}
		if f.ran[p.want] != 1 {
			t.Errorf("%s did not run while contained (%d %s)", name, w.Code, w.Body.String())
		}
	}
	for _, p := range []string{"/v1/obligation-disputes/dsp-1", "/v1/obligations/o1/disputes"} {
		if w := do(h, http.MethodGet, p, nil); w.Code != http.StatusOK {
			t.Errorf("read %s refused while contained: %d %s", p, w.Code, w.Body.String())
		}
	}
	for _, p := range []string{"/v1/obligations/o1/disputes"} {
		if w := do(h, http.MethodPost, p, domain.RaiseDisputeRequest{Reason: "r", EvidenceRefs: []string{"v"}}); w.Code != http.StatusCreated {
			t.Errorf("raising a dispute refused while contained: %d %s", w.Code, w.Body.String())
		}
	}
	// the guard is asked for the dispute's own entity and the finalization class, and only by the two finalizing commands
	for _, a := range g.asked {
		if a != "le-1/DISPUTE_FINALIZATION" && a != "le-2/DISPUTE_FINALIZATION" {
			t.Fatalf("guard asked %v", g.asked)
		}
	}
	if len(g.asked) != 3 {
		t.Fatalf("expected 3 guard checks (resolve, successor, resolve on le-2), got %v", g.asked)
	}
}

// Authorization comes first: a caller who may not resolve learns nothing about containment, and containment is checked
// before the store command's own checks, so lifting the switch adds no bypass.
func TestContainment_AuthorizationFirst_AndLiftingAddsNoBypass(t *testing.T) {
	g := &scopedGuard{entity: "le-1", class: containment.ClassDisputeFinalization}
	h, f := containedHandler(g)
	h.authz = &stubAuthzClient{deny: true}
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", resolveBody()); w.Code != http.StatusForbidden || len(g.asked) != 0 {
		t.Fatalf("denied caller: %d asked=%v", w.Code, g.asked)
	}
	// nothing contained: the normal gates of the command still refuse
	h, f = containedHandler(allowGuard{})
	f.resolveErr = domain.ErrDisputeSegregationOfDuties
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", resolveBody()); w.Code != http.StatusForbidden {
		t.Fatalf("not contained, segregation of duties must still refuse: %d %s", w.Code, w.Body.String())
	}
	bad := resolveBody()
	bad.EvidenceRefs = nil
	if w := do(h, http.MethodPost, "/v1/obligation-disputes/dsp-1/resolve", bad); w.Code == http.StatusOK {
		t.Fatalf("not contained, incomplete decision accepted: %d", w.Code)
	}
}

// --- the /v1/containment-switches API ---

type fakeBackend struct {
	containment.Backend
	approveCalls int
	sw           *containment.Switch
}

func (f *fakeBackend) Get(context.Context, string) (*containment.Switch, error) { return f.sw, nil }
func (f *fakeBackend) Approve(_ context.Context, _ string, _ int64, _ containment.Audit) (*containment.Switch, error) {
	f.approveCalls++
	return f.sw, nil
}

func containmentAPIRouter(api *containment.API) chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	containment.Routes(r, api)
	return r
}

func TestContainmentAPI_UnwiredIsUnavailable_DeniedIsForbidden_VersionIsMandatory(t *testing.T) {
	w := httptest.NewRecorder()
	containmentAPIRouter(&containment.API{}).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != "containment_unavailable" {
		t.Fatalf("unwired API: %d %s", w.Code, w.Body.String())
	}

	fb := &fakeBackend{sw: &containment.Switch{SwitchID: "s1", LegalEntityID: "le-A", Status: containment.StatusProposed, RowVersion: 1}}
	var asked []string
	api := &containment.API{Backend: fb, Authorize: func(_ context.Context, _, entity, action string) error {
		asked = append(asked, entity+"/"+action)
		if action == containment.ActionApprove {
			return containment.ErrDenied
		}
		return nil
	}}
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusForbidden || fb.approveCalls != 0 || len(asked) != 1 || asked[0] != "le-A/CONTAINMENT_SWITCH_APPROVE" {
		t.Fatalf("denied approve: %d calls=%d asked=%v", w.Code, fb.approveCalls, asked)
	}

	api.Authorize = func(context.Context, string, string, string) error { return nil }
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{}))
	if w.Code != http.StatusPreconditionRequired || codeOf(t, w) != "expected_version_required" || fb.approveCalls != 0 {
		t.Fatalf("approve without expected_version: %d %s", w.Code, w.Body.String())
	}

	api.Authorize = func(context.Context, string, string, string) error { return errors.New("authz down") }
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusServiceUnavailable || fb.approveCalls != 0 {
		t.Fatalf("authorization outage must refuse: %d", w.Code)
	}
}
