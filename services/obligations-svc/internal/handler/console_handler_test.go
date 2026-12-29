package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/envelope"
	"zoiko.io/obligations-svc/internal/handler"
	svcmiddleware "zoiko.io/obligations-svc/internal/middleware"
	"zoiko.io/obligations-svc/internal/policyctl"
)

// stubLinks records what the handler asks of the control-link store.
type stubLinks struct {
	linked  []domain.LinkControlParams
	ended   []domain.EndControlLinkParams
	list    []*domain.ControlLink
	linkErr error
	endErr  error
}

func (s *stubLinks) LinkControl(_ context.Context, p domain.LinkControlParams) (*domain.ControlLink, error) {
	s.linked = append(s.linked, p)
	if s.linkErr != nil {
		return nil, s.linkErr
	}
	title := p.ControlTitle
	return &domain.ControlLink{LinkID: "link-1", ObligationID: p.ObligationID, ControlRef: p.ControlRef, ControlTitle: &title,
		LinkedBy: p.ActorPrincipalID, LinkedAt: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}, nil
}

func (s *stubLinks) ListControlLinks(context.Context, string, bool) ([]*domain.ControlLink, error) {
	return s.list, nil
}

func (s *stubLinks) EndControlLink(_ context.Context, p domain.EndControlLinkParams) (*domain.ControlLink, error) {
	s.ended = append(s.ended, p)
	if s.endErr != nil {
		return nil, s.endErr
	}
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	return &domain.ControlLink{LinkID: p.LinkID, ObligationID: p.ObligationID, ControlRef: "CS-07", EndedAt: &now,
		EndedBy: &p.ActorPrincipalID, EndReason: &p.Reason}, nil
}

// stubPolicy answers control lookups.
type stubPolicy struct {
	control *policyctl.Control
	err     error
	asked   []string
}

func (s *stubPolicy) Resolve(_ context.Context, ref, _ string) (*policyctl.Control, error) {
	s.asked = append(s.asked, ref)
	return s.control, s.err
}

type consoleRig struct {
	store  *stubStore
	links  *stubLinks
	policy *stubPolicy
	authz  *actionAuthz
	router chi.Router
}

func newConsoleRig(t *testing.T) *consoleRig {
	t.Helper()
	rig := &consoleRig{
		store:  &stubStore{findObligation: &domain.Obligation{ObligationID: tOblID, LegalEntityID: tLE, ObligationStatus: "OPEN", Version: 2}},
		links:  &stubLinks{},
		policy: &stubPolicy{control: &policyctl.Control{ControlRef: "CS-07", Title: "Vendor security review"}},
		authz:  &actionAuthz{deny: map[string]bool{}},
	}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(rig.store, &stubValidator{}, rig.authz, zap.NewNop()).
		WithControlLinks(rig.links).WithPolicyControls(rig.policy).
		WithClocks(&stubClocks{clock: &domain.Clock{ClockID: tClockID, ObligationID: tOblID, LegalEntityID: tLE,
			ClockClass: domain.ClockClassHardLegal, StoredState: domain.ClockStateActive, DueAt: time.Now().Add(48 * time.Hour)}},
			&stubCalc{}, &stubWorkflow{})
	handler.RegisterRoutes(r, h)
	rig.router = r
	return rig
}

func (rig *consoleRig) do(t *testing.T, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := withIdentity(httptest.NewRequest(method, path, bytes.NewBufferString(body)))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	rig.router.ServeHTTP(w, req)
	return w
}

// A link is made only to a control policy-svc confirms, and records the
// title policy-svc gave it.
func TestConsole_LinkControl_ConfirmsTheControlInPolicySvc(t *testing.T) {
	rig := newConsoleRig(t)
	w := rig.do(t, http.MethodPost, "/v1/obligations/"+tOblID+"/controls", `{"control_ref":" CS-07 "}`, key)
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if len(rig.policy.asked) != 1 || rig.policy.asked[0] != "CS-07" {
		t.Fatalf("policy-svc asked %v, want [CS-07]", rig.policy.asked)
	}
	if len(rig.links.linked) != 1 {
		t.Fatalf("store asked %d times", len(rig.links.linked))
	}
	got := rig.links.linked[0]
	if got.ControlRef != "CS-07" || got.ControlTitle != "Vendor security review" || got.ActorPrincipalID != testPrincipal || got.ObligationID != tOblID {
		t.Fatalf("link params %+v", got)
	}
	if !rig.store.idempotencyStored {
		t.Fatal("the Idempotency-Key was not recorded against the link")
	}
}

// Fail closed: unknown control 404, policy-svc refusing the caller 403,
// policy-svc unreachable 503 — and nothing is written in any of them.
func TestConsole_LinkControl_FailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"unknown control", domain.ErrControlNotFound, 404, "control_not_found"},
		{"policy refuses the caller", domain.ErrAuthorizationDenied, 403, "forbidden"},
		{"policy unreachable", domain.ErrPolicyServiceUnavailable, 503, "policy_service_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newConsoleRig(t)
			rig.policy.control, rig.policy.err = nil, tc.err
			w := rig.do(t, http.MethodPost, "/v1/obligations/"+tOblID+"/controls", `{"control_ref":"CS-99"}`, key)
			if w.Code != tc.status || code(t, w) != tc.code {
				t.Fatalf("got %d %q, want %d %q: %s", w.Code, code(t, w), tc.status, tc.code, w.Body)
			}
			if len(rig.links.linked) != 0 {
				t.Fatal("a link was written for an unconfirmed control")
			}
		})
	}
}

// The link needs an Idempotency-Key and OBLIGATION_UPDATE on the
// obligation's entity; a refused caller never reaches policy-svc.
func TestConsole_LinkControl_NeedsKeyAndUpdateGrant(t *testing.T) {
	rig := newConsoleRig(t)
	w := rig.do(t, http.MethodPost, "/v1/obligations/"+tOblID+"/controls", `{"control_ref":"CS-07"}`, nil)
	if w.Code != http.StatusBadRequest || code(t, w) != "idempotency_key_required" {
		t.Fatalf("no key: %d %q", w.Code, code(t, w))
	}
	rig.authz.deny["OBLIGATION_UPDATE"] = true
	w = rig.do(t, http.MethodPost, "/v1/obligations/"+tOblID+"/controls", `{"control_ref":"CS-07"}`, key)
	if w.Code != http.StatusForbidden {
		t.Fatalf("denied caller: %d %s", w.Code, w.Body)
	}
	if len(rig.policy.asked) != 0 || len(rig.links.linked) != 0 {
		t.Fatal("a refused caller reached policy-svc or the store")
	}
	w = rig.do(t, http.MethodPost, "/v1/obligations/"+tOblID+"/controls", `{"control_ref":""}`, key)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("blank control_ref: %d", w.Code)
	}
}

// A retry with the same key answers the first link (200) without asking
// policy-svc or writing again; a key used for another resource is 409.
func TestConsole_LinkControl_ReplayReturnsTheFirstLink(t *testing.T) {
	rig := newConsoleRig(t)
	rig.store.idempotencyResult.alreadyProcessed = true
	rig.store.idempotencyResult.existingResourceID = "link-1"
	rig.store.idempotencyResult.existingResourceType = "control_link"
	rig.links.list = []*domain.ControlLink{{LinkID: "link-1", ObligationID: tOblID, ControlRef: "CS-07"}}
	w := rig.do(t, http.MethodPost, "/v1/obligations/"+tOblID+"/controls", `{"control_ref":"CS-07"}`, key)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"link-1"`) {
		t.Fatalf("replay: %d %s", w.Code, w.Body)
	}
	if len(rig.policy.asked) != 0 || len(rig.links.linked) != 0 {
		t.Fatal("a replay asked policy-svc or wrote again")
	}
	rig.store.idempotencyResult.existingResourceType = "obligation"
	w = rig.do(t, http.MethodPost, "/v1/obligations/"+tOblID+"/controls", `{"control_ref":"CS-07"}`, key)
	if w.Code != http.StatusConflict {
		t.Fatalf("cross-resource key: %d", w.Code)
	}
}

// An Idempotency-Key replay of POST /v1/obligations answered the stored
// obligation before any authorization, so anyone in the tenant who held the
// key and the body read the record — hr.director@, with no obligation grant,
// got admin@'s obligation as a 200 (live test 21 Dec 2026). A replay is
// answered only to the person who made the request, and only while they may
// still create at that entity.
func TestCreateObligation_KeyReplayIsOnlyForTheCreator(t *testing.T) {
	replay := func(rig *consoleRig) *httptest.ResponseRecorder {
		req := withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations", bytes.NewBufferString(validCreateBody())))
		req = req.WithContext(envelope.WithEnvelope(req.Context(), envelope.Envelope{IdempotencyKey: "k-1"}))
		w := httptest.NewRecorder()
		rig.router.ServeHTTP(w, req)
		return w
	}
	setup := func(creator string) *consoleRig {
		rig := newConsoleRig(t)
		rig.store.idempotencyResult.alreadyProcessed = true
		rig.store.idempotencyResult.existingResourceID = tOblID
		rig.store.idempotencyResult.existingResourceType = "obligation"
		rig.store.findObligation.CreatedByPrincipalID = creator
		return rig
	}

	w := replay(setup("someone-else"))
	if w.Code != http.StatusConflict || strings.Contains(w.Body.String(), tOblID) {
		t.Fatalf("another person's key: expected 409 without the record, got %d %s", w.Code, w.Body)
	}

	rig := setup(testPrincipal)
	rig.authz.deny["OBLIGATION_CREATE"] = true
	if w := replay(rig); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), tOblID) {
		t.Fatalf("creator without the grant: expected 403 without the record, got %d %s", w.Code, w.Body)
	}

	if w := replay(setup(testPrincipal)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tOblID) {
		t.Fatalf("the creator's own replay: expected 200 with the record, got %d %s", w.Code, w.Body)
	}
}

// A duplicate live link is 409, an ended link cannot be ended again (409),
// and ending needs a reason.
func TestConsole_ControlLink_DuplicateAndEnd(t *testing.T) {
	rig := newConsoleRig(t)
	rig.links.linkErr = domain.ErrControlLinkExists
	w := rig.do(t, http.MethodPost, "/v1/obligations/"+tOblID+"/controls", `{"control_ref":"CS-07"}`, key)
	if w.Code != http.StatusConflict || code(t, w) != "control_already_linked" {
		t.Fatalf("duplicate: %d %q", w.Code, code(t, w))
	}

	end := "/v1/obligations/" + tOblID + "/controls/link-1/end"
	w = rig.do(t, http.MethodPost, end, `{"reason":"  "}`, key)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("blank reason: %d", w.Code)
	}
	w = rig.do(t, http.MethodPost, end, `{"reason":"control retired"}`, key)
	if w.Code != http.StatusOK || len(rig.links.ended) != 1 || rig.links.ended[0].Reason != "control retired" {
		t.Fatalf("end: %d %s %+v", w.Code, w.Body, rig.links.ended)
	}
	rig.links.endErr = domain.ErrControlLinkEnded
	w = rig.do(t, http.MethodPost, end, `{"reason":"again"}`, key)
	if w.Code != http.StatusConflict || code(t, w) != "control_link_ended" {
		t.Fatalf("end twice: %d %q", w.Code, code(t, w))
	}
}

// Without the link store wired, the routes answer 503 rather than pretending.
func TestConsole_ControlLinks_UnwiredIs503(t *testing.T) {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(&stubStore{}, &stubValidator{}, &stubAuthz{}, zap.NewNop()))
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/v1/obligations/"+tOblID+"/controls", nil))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", w.Code)
	}
}

// Title, description and owner travel from the create body to the store,
// and an over-long title is refused before any write.
func TestConsole_CreateObligation_CarriesTitleDescriptionOwner(t *testing.T) {
	st := &stubStore{obligation: &domain.Obligation{ObligationID: "o-1", LegalEntityID: "2e000000-0000-4000-8000-000000000001"}, obligationCreated: true}
	r := newTestRouter(st)
	body := strings.Replace(validCreateBody(), `"created_by_principal_id": "admin-1"`,
		`"created_by_principal_id": "admin-1", "title": "Vendor security assessment", "description": "Annual review", "owner_principal_id": "77777777-7777-7777-7777-777777777777"`, 1)
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations", bytes.NewBufferString(body)))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	p := st.createParams
	if p.Title != "Vendor security assessment" || p.Description != "Annual review" || p.OwnerPrincipalID != "77777777-7777-7777-7777-777777777777" {
		t.Fatalf("params %+v", p)
	}

	st2 := &stubStore{obligation: &domain.Obligation{ObligationID: "o-1"}, obligationCreated: true}
	long := strings.Repeat("x", 201)
	body = strings.Replace(validCreateBody(), `"created_by_principal_id": "admin-1"`, `"created_by_principal_id": "admin-1", "title": "`+long+`"`, 1)
	req = withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations", bytes.NewBufferString(body)))
	w = httptest.NewRecorder()
	newTestRouter(st2).ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || st2.createParams.ObligationCode != "" {
		t.Fatalf("long title: %d, store reached: %v", w.Code, st2.createParams.ObligationCode != "")
	}
}

// PATCH of title / owner needs If-Match (428), refuses blanking them (400),
// and hands the store exactly what was sent.
func TestConsole_PatchObligation_TitleAndOwner(t *testing.T) {
	st := &stubStore{findObligation: &domain.Obligation{ObligationID: tOblID, LegalEntityID: tLE, Version: 3},
		updated: &domain.Obligation{ObligationID: tOblID, LegalEntityID: tLE, Version: 4}}
	r := newTestRouter(st)
	send := func(body string, hdr map[string]string) *httptest.ResponseRecorder {
		req := withIdentity(httptest.NewRequest(http.MethodPatch, "/v1/obligations/"+tOblID, bytes.NewBufferString(body)))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	if w := send(`{"title":"New title"}`, nil); w.Code != http.StatusPreconditionRequired {
		t.Fatalf("no If-Match: %d", w.Code)
	}
	if w := send(`{"title":"  "}`, map[string]string{"If-Match": `"3"`}); w.Code != http.StatusBadRequest {
		t.Fatalf("blank title: %d", w.Code)
	}
	if w := send(`{"owner_principal_id":""}`, map[string]string{"If-Match": `"3"`}); w.Code != http.StatusBadRequest {
		t.Fatalf("blank owner: %d", w.Code)
	}
	w := send(`{"title":"New title","description":"","owner_principal_id":"55555555-5555-5555-5555-555555555555"}`, map[string]string{"If-Match": `"3"`})
	if w.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}
	p := st.updateParams
	if p.Title == nil || *p.Title != "New title" || p.Description == nil || *p.Description != "" ||
		p.OwnerPrincipalID == nil || *p.OwnerPrincipalID != "55555555-5555-5555-5555-555555555555" || p.ExpectedVersion != 3 {
		t.Fatalf("update params %+v", p)
	}
}

// evidenceStore captures the evidence the extended transition hands the store.
type evidenceStore struct {
	*stubStore
	got domain.ExtendedTransitionEvidence
}

func (s *evidenceStore) TransitionExtended(ctx context.Context, id, st string, v int, actor, corr string, e domain.ExtendedTransitionEvidence) (*domain.Obligation, bool, error) {
	s.got = e
	return s.stubStore.TransitionExtended(ctx, id, st, v, actor, corr, e)
}

// The extended transition takes the documented snake_case body (it used to
// refuse every one of them as invalid_json: the evidence struct had no tags).
func TestConsole_TransitionExtended_AcceptsTheDocumentedSnakeCaseBody(t *testing.T) {
	ob := &domain.Obligation{ObligationID: tOblID, LegalEntityID: tLE, LifecycleModel: "EXTENDED", ObligationStatus: "PLANNED", Version: 1}
	st := &evidenceStore{stubStore: &stubStore{findObligation: ob, updated: ob, transitioned: true}}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(st, &stubValidator{}, &stubAuthz{}, zap.NewNop()))
	body := `{"obligation_status":"ACTIVE","trigger_description":"Year end 31 March","calculation_method":"Nine months after year end","fulfillment_evidence_ref":"evidence://x"}`
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations/"+tOblID+"/transition", bytes.NewBufferString(body)))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if st.got.TriggerDescription != "Year end 31 March" || st.got.CalculationMethod != "Nine months after year end" || st.got.FulfillmentEvidenceRef != "evidence://x" {
		t.Fatalf("evidence reached the store as %+v", st.got)
	}
}

// The entity clock list needs a valid legal_entity_id and OBLIGATION_READ
// on it, and returns each clock resolved.
func TestConsole_ListEntityClocks(t *testing.T) {
	rig := newConsoleRig(t)
	if w := rig.do(t, http.MethodGet, "/v1/obligation-clocks", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("no entity: %d", w.Code)
	}
	if w := rig.do(t, http.MethodGet, "/v1/obligation-clocks?legal_entity_id=not-a-uuid", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("bad entity: %d", w.Code)
	}
	const le = "22222222-2222-2222-2222-222222222222"
	w := rig.do(t, http.MethodGet, "/v1/obligation-clocks?legal_entity_id="+le, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var clocks []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &clocks); err != nil || len(clocks) != 1 || clocks[0]["clock_state"] == nil {
		t.Fatalf("body %s (%v)", w.Body, err)
	}
	rig.authz.deny["OBLIGATION_READ"] = true
	if w := rig.do(t, http.MethodGet, "/v1/obligation-clocks?legal_entity_id="+le, "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", w.Code)
	}
}
