package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/counterparty-management-svc/internal/domain"
	"zoiko.io/counterparty-management-svc/internal/middleware"
)

// ---- counterparties -------------------------------------------------------------------------------------------

// cpVStore makes the stub honour the optional expected version the way PgStore does: compared with the row's current
// row_version before the change, which then bumps it.
type cpVStore struct{ *stubStore }

func (s cpVStore) UpdateCounterparty(ctx context.Context, c *domain.Counterparty) error {
	cur, ok := s.counterparties[c.CounterpartyID]
	if !ok {
		return domain.ErrCounterpartyNotFound
	}
	if err := domain.CheckExpectedVersion(ctx, cur.RowVersion); err != nil {
		return err
	}
	c.RowVersion = cur.RowVersion + 1
	s.counterparties[c.CounterpartyID] = c
	return nil
}

func (s cpVStore) UpdateComplianceStatus(ctx context.Context, id, status string) (*domain.Counterparty, error) {
	c, ok := s.counterparties[id]
	if !ok {
		return nil, domain.ErrCounterpartyNotFound
	}
	if err := domain.CheckExpectedVersion(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	c.ComplianceStatus = status
	c.RowVersion++
	return c, nil
}

func cpRouter(s *stubStore) chi.Router {
	h := New(cpVStore{s}, &stubPublisher{}, &stubAuthzClient{}, zap.NewNop())
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	return r
}

func vReq(method, path string, body interface{}, header string) *http.Request {
	req := buildRequest(method, path, body)
	if header != "" {
		req.Header.Set("X-Expected-Version", header)
	}
	return req
}

func asMap(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("not json: %s", w.Body.String())
	}
	return m
}

// versionCases drives one command through absent / match / mismatch / malformed. reset puts the aggregate back at
// row_version 3, unchanged; unchanged reports that a refused command left it so.
type versionCase struct {
	name      string
	method    string
	path      string
	payload   map[string]interface{} // command fields besides expected_version
	reset     func()
	unchanged func() bool
	router    http.Handler
}

func runVersionCase(t *testing.T, c versionCase) {
	t.Helper()
	body := func(extra map[string]interface{}) map[string]interface{} {
		m := map[string]interface{}{}
		for k, v := range c.payload {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	send := func(b map[string]interface{}, header string) *httptest.ResponseRecorder {
		c.reset()
		w := httptest.NewRecorder()
		c.router.ServeHTTP(w, vReq(c.method, c.path, b, header))
		return w
	}

	// absent: behaviour as before, new row_version returned
	if w := send(body(nil), ""); w.Code != http.StatusOK || asMap(t, w)["row_version"].(float64) != 4 {
		t.Fatalf("%s absent: %d %s", c.name, w.Code, w.Body.String())
	}
	// match via body and via header
	if w := send(body(map[string]interface{}{"expected_version": 3}), ""); w.Code != http.StatusOK || asMap(t, w)["row_version"].(float64) != 4 {
		t.Fatalf("%s body match: %d %s", c.name, w.Code, w.Body.String())
	}
	if w := send(body(nil), "3"); w.Code != http.StatusOK || asMap(t, w)["row_version"].(float64) != 4 {
		t.Fatalf("%s header match: %d %s", c.name, w.Code, w.Body.String())
	}
	// mismatch: 409, stable code, current row_version, nothing changed
	for name, w := range map[string]*httptest.ResponseRecorder{
		"body":   send(body(map[string]interface{}{"expected_version": 2}), ""),
		"header": send(body(nil), "2"),
	} {
		m := asMap(t, w)
		if w.Code != http.StatusConflict || m["code"] != "version_conflict" || m["error"] != "version_conflict" || m["row_version"].(float64) != 3 || m["expected_version"].(float64) != 2 {
			t.Fatalf("%s mismatch via %s: %d %s", c.name, name, w.Code, w.Body.String())
		}
		if !c.unchanged() {
			t.Fatalf("%s mismatch via %s changed the aggregate", c.name, name)
		}
	}
	// malformed: 400, nothing changed
	for name, w := range map[string]*httptest.ResponseRecorder{
		"zero body":       send(body(map[string]interface{}{"expected_version": 0}), ""),
		"negative body":   send(body(map[string]interface{}{"expected_version": -4}), ""),
		"string body":     send(body(map[string]interface{}{"expected_version": "abc"}), ""),
		"float body":      send(body(map[string]interface{}{"expected_version": 1.5}), ""),
		"non-int header":  send(body(nil), "abc"),
		"zero header":     send(body(nil), "0"),
		"negative header": send(body(nil), "-1"),
		"header vs body":  send(body(map[string]interface{}{"expected_version": 3}), "4"),
	} {
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s %s: %d %s", c.name, name, w.Code, w.Body.String())
		}
		if !c.unchanged() {
			t.Fatalf("%s %s changed the aggregate", c.name, name)
		}
	}

	// REQUIRE_EXPECTED_VERSION on: a command that states no version is refused (428) and changes nothing; a stated
	// version still works, and a stale or malformed one is still 409 / 400.
	domain.SetRequireExpectedVersion(true)
	defer domain.SetRequireExpectedVersion(false)
	for name, w := range map[string]*httptest.ResponseRecorder{"no version": send(body(nil), "")} {
		m := asMap(t, w)
		if w.Code != http.StatusPreconditionRequired || m["code"] != "expected_version_required" || m["error"] != "expected_version_required" {
			t.Fatalf("%s required (%s): %d %s", c.name, name, w.Code, w.Body.String())
		}
		if !c.unchanged() {
			t.Fatalf("%s required (%s) changed the aggregate", c.name, name)
		}
	}
	if w := send(body(map[string]interface{}{"expected_version": 3}), ""); w.Code != http.StatusOK {
		t.Fatalf("%s required, body version: %d %s", c.name, w.Code, w.Body.String())
	}
	if w := send(body(nil), "3"); w.Code != http.StatusOK {
		t.Fatalf("%s required, header version: %d %s", c.name, w.Code, w.Body.String())
	}
	if w := send(body(map[string]interface{}{"expected_version": 2}), ""); w.Code != http.StatusConflict {
		t.Fatalf("%s required, stale version: %d %s", c.name, w.Code, w.Body.String())
	}
	if w := send(body(map[string]interface{}{"expected_version": 0}), ""); w.Code != http.StatusBadRequest {
		t.Fatalf("%s required, malformed version: %d %s", c.name, w.Code, w.Body.String())
	}
}

func TestExpectedVersion_Counterparty(t *testing.T) {
	s := newStubStore()
	reset := func() {
		s.counterparties["cp-1"] = &domain.Counterparty{CounterpartyID: "cp-1", LegalEntityID: "le-1", Name: "Acme",
			Status: domain.StatusActive, ComplianceStatus: "PENDING", RowVersion: 3}
	}
	r := cpRouter(s)
	runVersionCase(t, versionCase{name: "update", method: http.MethodPut, path: "/v1/counterparties/cp-1",
		payload: map[string]interface{}{"name": "Acme 2"}, reset: reset, router: r,
		unchanged: func() bool { c := s.counterparties["cp-1"]; return c.Name == "Acme" && c.RowVersion == 3 }})
	runVersionCase(t, versionCase{name: "compliance", method: http.MethodPost, path: "/v1/counterparties/cp-1/compliance",
		payload: map[string]interface{}{"compliance_status": "VERIFIED"}, reset: reset, router: r,
		unchanged: func() bool {
			c := s.counterparties["cp-1"]
			return c.ComplianceStatus == "PENDING" && c.RowVersion == 3
		}})
}

func TestCounterpartyGet_ReturnsRowVersion(t *testing.T) {
	s := newStubStore()
	s.counterparties["cp-1"] = &domain.Counterparty{CounterpartyID: "cp-1", RowVersion: 7}
	w := httptest.NewRecorder()
	cpRouter(s).ServeHTTP(w, buildRequest(http.MethodGet, "/v1/counterparties/cp-1", nil))
	if w.Code != http.StatusOK || asMap(t, w)["row_version"].(float64) != 7 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

// ---- CRM relationships and opportunities ----------------------------------------------------------------------

type crmVStore struct{ *crmStubStore }

func (s crmVStore) relMove(ctx context.Context, status domain.RelationshipStatus) (*domain.Relationship, error) {
	if err := domain.CheckExpectedVersion(ctx, s.rel.RowVersion); err != nil {
		return nil, err
	}
	s.rel.Status = status
	s.rel.RowVersion++
	return s.rel, nil
}
func (s crmVStore) ConfirmPartyLink(ctx context.Context, p domain.ConfirmPartyLinkParams) (*domain.Relationship, error) {
	if err := domain.CheckExpectedVersion(ctx, s.rel.RowVersion); err != nil {
		return nil, err
	}
	s.rel.PartyLinkStatus = domain.PartyLinkConfirmed
	s.rel.RowVersion++
	return s.rel, nil
}
func (s crmVStore) ActivateRelationship(ctx context.Context, _ domain.ActivateRelationshipParams) (*domain.Relationship, error) {
	return s.relMove(ctx, domain.RelationshipActive)
}
func (s crmVStore) MarkDormant(ctx context.Context, _ domain.MarkDormantParams) (*domain.Relationship, error) {
	return s.relMove(ctx, domain.RelationshipDormant)
}
func (s crmVStore) CloseRelationship(ctx context.Context, _ domain.CloseRelationshipParams) (*domain.Relationship, error) {
	return s.relMove(ctx, domain.RelationshipClosed)
}
func (s crmVStore) MergeCRMProfile(ctx context.Context, _ domain.MergeCRMProfileParams) (*domain.Relationship, error) {
	return s.relMove(ctx, domain.RelationshipMerged)
}
func (s crmVStore) UpdateStage(ctx context.Context, p domain.UpdateStageParams) (*domain.Opportunity, error) {
	if err := domain.CheckExpectedVersion(ctx, s.opp.RowVersion); err != nil {
		return nil, err
	}
	s.opp.Stage = p.Stage
	s.opp.RowVersion++
	return s.opp, nil
}
func (s crmVStore) CloseOpportunity(ctx context.Context, _ domain.CloseOpportunityParams) (*domain.Opportunity, error) {
	if err := domain.CheckExpectedVersion(ctx, s.opp.RowVersion); err != nil {
		return nil, err
	}
	s.opp.Status = domain.OpportunityClosed
	s.opp.RowVersion++
	return s.opp, nil
}

func TestExpectedVersion_CRMCommands(t *testing.T) {
	st := newCRMStub()
	router := crmVRouter(crmVStore{st})
	resetRel := func() {
		st.rel = &domain.Relationship{RelationshipID: "rel-1", LegalEntityID: "le-1", Status: domain.RelationshipProspect,
			PartyLinkStatus: domain.PartyLinkCandidate, RowVersion: 3}
	}
	relUnchanged := func() bool {
		return st.rel.Status == domain.RelationshipProspect && st.rel.PartyLinkStatus == domain.PartyLinkCandidate && st.rel.RowVersion == 3
	}
	resetOpp := func() {
		st.opp = &domain.Opportunity{OpportunityID: "opp-1", LegalEntityID: "le-1", Stage: domain.StageLead, Status: domain.OpportunityOpen, RowVersion: 3}
	}
	oppUnchanged := func() bool {
		return st.opp.Stage == domain.StageLead && st.opp.Status == domain.OpportunityOpen && st.opp.RowVersion == 3
	}
	rel := "/v1/relationships/rel-1/"
	for _, c := range []versionCase{
		{name: "confirm-party-link", path: rel + "confirm-party-link", payload: map[string]interface{}{"counterparty_id": "cp-1"}, reset: resetRel, unchanged: relUnchanged},
		{name: "activate", path: rel + "activate", payload: map[string]interface{}{}, reset: resetRel, unchanged: relUnchanged},
		{name: "mark-dormant", path: rel + "mark-dormant", payload: map[string]interface{}{"reason": "quiet"}, reset: resetRel, unchanged: relUnchanged},
		{name: "close relationship", path: rel + "close", payload: map[string]interface{}{"closure_reason": "done"}, reset: resetRel, unchanged: relUnchanged},
		{name: "merge", path: rel + "merge", payload: map[string]interface{}{"target_relationship_id": "rel-2"}, reset: resetRel, unchanged: relUnchanged},
		{name: "stage", path: "/v1/opportunities/opp-1/stage", payload: map[string]interface{}{"stage": "QUALIFIED"}, reset: resetOpp, unchanged: oppUnchanged},
		{name: "close opportunity", path: "/v1/opportunities/opp-1/close", payload: map[string]interface{}{"won": true}, reset: resetOpp, unchanged: oppUnchanged},
	} {
		c.method, c.router = http.MethodPost, router
		t.Run(c.name, func(t *testing.T) { runVersionCase(t, c) })
	}
}

// A bodyless activate (the pre-existing way to call it) still works, with and without the header.
func TestExpectedVersion_ActivateWithoutBody(t *testing.T) {
	st := newCRMStub()
	st.rel.RowVersion = 3
	router := crmVRouter(crmVStore{st})
	req := httptest.NewRequest(http.MethodPost, "/v1/relationships/rel-1/activate", strings.NewReader(""))
	req.Header.Set("X-Tenant-Id", "tenant-test-01")
	req.Header.Set("X-Principal-Id", "principal-test-01")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || asMap(t, w)["row_version"].(float64) != 4 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestCRMGet_ReturnsRowVersion(t *testing.T) {
	st := newCRMStub()
	st.rel.RowVersion, st.opp.RowVersion = 5, 6
	router := crmVRouter(crmVStore{st})
	for path, want := range map[string]float64{"/v1/relationships/rel-1": 5, "/v1/opportunities/opp-1": 6} {
		w := do(router, http.MethodGet, path, "", true)
		if w.Code != http.StatusOK || asMap(t, w)["row_version"].(float64) != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
}

func crmVRouter(st crmVStore) http.Handler {
	h := New(newStubStore(), &recordingPublisher{}, &recordingAuthz{}, zap.NewNop())
	r := chi.NewRouter()
	RegisterCRMRoutes(r, h, st)
	return r
}

// GetCounterparty returns a copy, as a database read does, so the handler's edits to it do not alias the stored row.
func (s cpVStore) GetCounterparty(ctx context.Context, id string) (*domain.Counterparty, error) {
	c, err := s.stubStore.GetCounterparty(ctx, id)
	if err != nil {
		return nil, err
	}
	cp := *c
	return &cp, nil
}
