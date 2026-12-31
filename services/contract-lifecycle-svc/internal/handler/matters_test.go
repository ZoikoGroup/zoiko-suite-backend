package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/retention"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// fakeMatterStore implements only what these tests reach; calling anything else panics through the nil embedded
// interface, which is the point: a handler must not touch what the test did not expect.
type fakeMatterStore struct {
	store.MatterStore
	matter       *domain.Matter
	counsel      []domain.Counsel
	holdRequests []domain.HoldRequest
	closedWith   int
	closeCalled  bool
	finished     []string
	grants       []domain.AccessGrant
	// ListRegisterMatterDeadlines records what the handler passed.
	gotPrincipal string
	gotWithin    int
}

func (f *fakeMatterStore) GetMatter(context.Context, string) (*domain.Matter, error) {
	if f.matter == nil {
		return nil, domain.ErrMatterNotFound
	}
	return f.matter, nil
}
func (f *fakeMatterStore) ListCounsel(context.Context, string) ([]domain.Counsel, error) {
	return f.counsel, nil
}
func (f *fakeMatterStore) ListHoldRequests(context.Context, string) ([]domain.HoldRequest, error) {
	return append([]domain.HoldRequest(nil), f.holdRequests...), nil
}
func (f *fakeMatterStore) ListEvidence(context.Context, string) ([]domain.MatterEvidence, error) {
	return []domain.MatterEvidence{{EvidenceID: "e1", DocumentRef: "doc-1"}}, nil
}
func (f *fakeMatterStore) GetMatterDetail(context.Context, string, string) (*domain.MatterDetail, error) {
	return &domain.MatterDetail{Matter: *f.matter}, nil
}
func (f *fakeMatterStore) CloseMatter(_ context.Context, id string, _ domain.CloseMatterRequest, expected int, _ store.Audit) (*domain.Matter, error) {
	f.closeCalled, f.closedWith = true, expected
	m := *f.matter
	m.Status = domain.MatterClosed
	return &m, nil
}
func (f *fakeMatterStore) BeginHoldRequest(_ context.Context, id string, r domain.RequestHoldRequest, _ store.Audit) (*domain.HoldRequest, error) {
	return &domain.HoldRequest{RequestID: "hrq-1", MatterID: id, Status: "PENDING"}, nil
}
func (f *fakeMatterStore) FinishHoldRequest(_ context.Context, id, holdID, failure string, _ store.Audit) (*domain.HoldRequest, error) {
	f.finished = append(f.finished, holdID+"|"+failure)
	st := "CREATED"
	if holdID == "" {
		st = "FAILED"
	}
	return &domain.HoldRequest{RequestID: id, HoldID: holdID, Status: st, Failure: failure}, nil
}

type fakeHolds struct {
	createID  string
	createErr error
	statuses  map[string]string
	statusErr error
	created   int
	last      retention.DraftHoldRequest
}

func (f *fakeHolds) CreateDraftHold(_ context.Context, _ retention.Caller, r retention.DraftHoldRequest) (string, error) {
	f.created++
	f.last = r
	return f.createID, f.createErr
}
func (f *fakeHolds) HoldStatus(_ context.Context, _ retention.Caller, id string) (string, error) {
	return f.statuses[id], f.statusErr
}

func matterRig(m *domain.Matter, fs *fakeMatterStore, holds HoldRegistry, az *stubAuthzClient) http.Handler {
	logger, _ := zap.NewDevelopment()
	if az == nil {
		az = &stubAuthzClient{}
	}
	fs.matter = m
	r := chi.NewRouter()
	RegisterMatterRoutes(r, NewMatterHandler(New(newStubStore(), az, &stubGovernanceLogClient{}, logger), fs, holds))
	return r
}

func call(h http.Handler, principal, method, path string, body interface{}) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	r := httptest.NewRequest(method, path, &buf)
	r.Header.Set("X-Tenant-Id", "t1")
	if principal != "" {
		r.Header.Set("X-Principal-Id", principal)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func privileged() *domain.Matter {
	return &domain.Matter{MatterID: "mtr-1", LegalEntityID: "le-1", OpenedBy: "gc", Status: domain.MatterActive, PrivilegeClass: domain.PrivilegePrivileged}
}

func TestMatter_PrivilegedIsInvisibleOffTheAccessList(t *testing.T) {
	h := matterRig(privileged(), &fakeMatterStore{}, nil, nil)
	for _, p := range []string{"/v1/legal-matters/mtr-1", "/v1/legal-matters/mtr-1/issues", "/v1/legal-matters/mtr-1/events", "/v1/legal-matters/mtr-1/evidence"} {
		if w := call(h, "stranger", http.MethodGet, p, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s as a stranger: %d, want 404 (same as a missing matter)", p, w.Code)
		}
	}
	if w := call(h, "stranger", http.MethodPost, "/v1/legal-matters/mtr-1/close", domain.CloseMatterRequest{CloseBasis: "x"}); w.Code != http.StatusNotFound {
		t.Errorf("close as a stranger: %d, want 404", w.Code)
	}
	missing := matterRig(nil, &fakeMatterStore{}, nil, nil)
	if w := call(missing, "stranger", http.MethodGet, "/v1/legal-matters/mtr-1", nil); w.Code != http.StatusNotFound {
		t.Errorf("missing matter: %d", w.Code)
	}
	if w := call(h, "gc", http.MethodGet, "/v1/legal-matters/mtr-1", nil); w.Code != http.StatusOK {
		t.Errorf("opener: %d %s", w.Code, w.Body.String())
	}
}

func TestMatter_RoleAloneDoesNotOpenAPrivilegedMatter(t *testing.T) {
	// authorization allows everything; the access list still decides
	h := matterRig(privileged(), &fakeMatterStore{}, nil, &stubAuthzClient{})
	if w := call(h, "legal-admin-with-every-grant", http.MethodGet, "/v1/legal-matters/mtr-1", nil); w.Code != http.StatusNotFound {
		t.Fatalf("got %d: a role grant must not reveal a privileged matter", w.Code)
	}
	// and being on the list does not bypass authorization
	h = matterRig(privileged(), &fakeMatterStore{}, nil, &stubAuthzClient{deny: true})
	if w := call(h, "gc", http.MethodGet, "/v1/legal-matters/mtr-1", nil); w.Code != http.StatusForbidden {
		t.Fatalf("got %d: the access list must not replace the permission check", w.Code)
	}
}

func TestMatter_EvidenceNeedsTheListEvenWhenStandard(t *testing.T) {
	m := privileged()
	m.PrivilegeClass = domain.PrivilegeStandard
	h := matterRig(m, &fakeMatterStore{}, nil, nil)
	if w := call(h, "stranger", http.MethodGet, "/v1/legal-matters/mtr-1", nil); w.Code != http.StatusOK {
		t.Errorf("a standard matter is readable by role: %d", w.Code)
	}
	if w := call(h, "stranger", http.MethodGet, "/v1/legal-matters/mtr-1/evidence", nil); w.Code != http.StatusForbidden {
		t.Errorf("evidence to a principal off the list: %d, want 403", w.Code)
	}
	if w := call(h, "gc", http.MethodGet, "/v1/legal-matters/mtr-1/evidence", nil); w.Code != http.StatusOK {
		t.Errorf("evidence to the opener: %d", w.Code)
	}
}

// A VIEW grant opens the evidence of a STANDARD matter for reading, and never for linking more.
func TestMatter_ViewGrantCannotLinkEvidence(t *testing.T) {
	m := privileged()
	m.PrivilegeClass = domain.PrivilegeStandard
	fs := &fakeMatterStore{grants: []domain.AccessGrant{{PrincipalID: "auditor", Role: domain.AccessView, AccessFrom: "2000-01-01"}}}
	h := matterRig(m, fs, nil, nil)
	if w := call(h, "auditor", http.MethodGet, "/v1/legal-matters/mtr-1/evidence", nil); w.Code != http.StatusOK {
		t.Errorf("evidence read with a VIEW grant: %d", w.Code)
	}
	body := domain.AddEvidenceRequest{DocumentRef: "doc-1", Description: "Letter"}
	if w := call(h, "auditor", http.MethodPost, "/v1/legal-matters/mtr-1/evidence", body); w.Code != http.StatusForbidden {
		t.Errorf("evidence write with a VIEW grant: %d %s, want 403", w.Code, w.Body)
	}
}

func TestMatter_CloseChecksHoldsLive(t *testing.T) {
	reqs := []domain.HoldRequest{{RequestID: "r1", Status: "CREATED", HoldID: "h1"}, {RequestID: "r2", Status: "FAILED"}}
	cases := []struct {
		name     string
		holds    *fakeHolds
		nilHolds bool
		reqs     []domain.HoldRequest
		want     int
		closes   bool
	}{
		{"active hold blocks", &fakeHolds{statuses: map[string]string{"h1": "ACTIVE"}}, false, reqs, 422, false},
		{"draft hold blocks", &fakeHolds{statuses: map[string]string{"h1": "DRAFT"}}, false, reqs, 422, false},
		{"unknown status blocks", &fakeHolds{statuses: map[string]string{"h1": "SOMETHING_NEW"}}, false, reqs, 422, false},
		{"unreadable status fails closed", &fakeHolds{statusErr: errors.New("down")}, false, reqs, 503, false},
		{"no registry configured fails closed", nil, true, reqs, 503, false},
		{"pending request blocks", &fakeHolds{}, false, []domain.HoldRequest{{RequestID: "r1", Status: "PENDING"}}, 422, false},
		{"released hold lets it close", &fakeHolds{statuses: map[string]string{"h1": "RELEASED"}}, false, reqs, 200, true},
		{"voided hold lets it close", &fakeHolds{statuses: map[string]string{"h1": "VOIDED"}}, false, reqs, 200, true},
		{"only a failed request lets it close", &fakeHolds{}, false, []domain.HoldRequest{{RequestID: "r2", Status: "FAILED"}}, 200, true},
	}
	for _, c := range cases {
		fs := &fakeMatterStore{holdRequests: c.reqs}
		var reg HoldRegistry
		if !c.nilHolds {
			reg = c.holds
		}
		m := privileged()
		m.PrivilegeClass = domain.PrivilegeStandard
		w := call(matterRig(m, fs, reg, nil), "gc", http.MethodPost, "/v1/legal-matters/mtr-1/close", domain.CloseMatterRequest{CloseBasis: "done"})
		if w.Code != c.want || fs.closeCalled != c.closes {
			t.Errorf("%s: status %d closeCalled=%v, want %d/%v (%s)", c.name, w.Code, fs.closeCalled, c.want, c.closes, w.Body.String())
		}
		if c.closes && fs.closedWith != len(c.reqs) {
			t.Errorf("%s: close was told %d hold requests were checked, want %d", c.name, fs.closedWith, len(c.reqs))
		}
	}
}

func TestMatter_RequestHold(t *testing.T) {
	m := privileged()
	body := domain.RequestHoldRequest{Reason: "litigation reasonably anticipated", ScopeDescription: "all emails of X", Authority: "GC memo"}

	fs := &fakeMatterStore{}
	holds := &fakeHolds{createID: "hold-9"}
	w := call(matterRig(m, fs, holds, nil), "gc", http.MethodPost, "/v1/legal-matters/mtr-1/hold-requests", body)
	if w.Code != http.StatusCreated || holds.created != 1 || holds.last.MatterID != "mtr-1" {
		t.Fatalf("hold request: %d %s created=%d", w.Code, w.Body.String(), holds.created)
	}
	var got domain.HoldRequest
	_ = json.NewDecoder(w.Body).Decode(&got)
	if got.HoldID != "hold-9" || got.HoldStatus != "DRAFT" {
		t.Errorf("response: %+v (a request creates a DRAFT, never an active hold)", got)
	}

	fs = &fakeMatterStore{}
	holds = &fakeHolds{createErr: errors.New("registry refused")}
	w = call(matterRig(m, fs, holds, nil), "gc", http.MethodPost, "/v1/legal-matters/mtr-1/hold-requests", body)
	if w.Code != http.StatusBadGateway || len(fs.finished) != 1 || fs.finished[0] == "|" {
		t.Errorf("registry failure: %d finished=%v; the ask must be kept and marked FAILED", w.Code, fs.finished)
	}

	// no registry: refused before anything is recorded
	fs = &fakeMatterStore{}
	w = call(matterRig(m, fs, nil, nil), "gc", http.MethodPost, "/v1/legal-matters/mtr-1/hold-requests", body)
	if w.Code != http.StatusServiceUnavailable || len(fs.finished) != 0 {
		t.Errorf("no registry: %d", w.Code)
	}

	// closed matter takes no new hold request
	closed := privileged()
	closed.Status = domain.MatterClosed
	holds = &fakeHolds{createID: "x"}
	if w := call(matterRig(closed, &fakeMatterStore{}, holds, nil), "gc", http.MethodPost, "/v1/legal-matters/mtr-1/hold-requests", body); w.Code != http.StatusConflict || holds.created != 0 {
		t.Errorf("closed matter: %d created=%d", w.Code, holds.created)
	}
	if w := call(matterRig(m, &fakeMatterStore{}, holds, nil), "gc", http.MethodPost, "/v1/legal-matters/mtr-1/hold-requests", domain.RequestHoldRequest{Reason: "r"}); w.Code != http.StatusBadRequest {
		t.Errorf("incomplete body: %d", w.Code)
	}
}

func TestMatter_PrincipalRequiredAndHoldStatusIsLive(t *testing.T) {
	m := privileged()
	m.PrivilegeClass = domain.PrivilegeStandard
	fs := &fakeMatterStore{holdRequests: []domain.HoldRequest{{RequestID: "r1", Status: "CREATED", HoldID: "h1"}, {RequestID: "r2", Status: "CREATED", HoldID: "h2"}}}
	h := matterRig(m, fs, &fakeHolds{statuses: map[string]string{"h1": "ACTIVE"}}, nil)
	if w := call(h, "", http.MethodGet, "/v1/legal-matters/mtr-1", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("no principal: %d", w.Code)
	}
	w := call(h, "gc", http.MethodGet, "/v1/legal-matters/mtr-1/hold-requests", nil)
	var out struct {
		Holds []domain.HoldRequest `json:"hold_requests"`
	}
	_ = json.NewDecoder(w.Body).Decode(&out)
	if len(out.Holds) != 2 || out.Holds[0].HoldStatus != "ACTIVE" || out.Holds[1].HoldStatus != "" && out.Holds[1].HoldStatus != "UNAVAILABLE" {
		t.Errorf("hold statuses: %+v", out.Holds)
	}
}

func (f *fakeMatterStore) ListRegisterMatterDeadlines(_ context.Context, _, principal, _ string, within int) ([]domain.MatterDeadline, error) {
	f.gotPrincipal, f.gotWithin = principal, within
	return []domain.MatterDeadline{{DeadlineID: "d1", MatterID: "mtr-1", MatterTitle: "Acme v Zoiko", DueDate: "2026-03-10"}}, nil
}

func TestMatter_RegisterDeadlinesPassTheCallerAndNeedTheReadAction(t *testing.T) {
	ds := &fakeMatterStore{}
	h := matterRig(nil, ds, nil, nil)
	w := call(h, "gc", http.MethodGet, "/v1/legal-matter-deadlines?legal_entity_id=le-1&within_days=30", nil)
	if w.Code != http.StatusOK || ds.gotPrincipal != "gc" || ds.gotWithin != 30 {
		t.Fatalf("status %d principal %q within %d: %s", w.Code, ds.gotPrincipal, ds.gotWithin, w.Body)
	}
	if w := call(h, "gc", http.MethodGet, "/v1/legal-matter-deadlines", nil); w.Code != http.StatusBadRequest {
		t.Errorf("missing entity: %d, want 400", w.Code)
	}
	if w := call(h, "gc", http.MethodGet, "/v1/legal-matter-deadlines?legal_entity_id=le-1&within_days=0", nil); w.Code != http.StatusBadRequest {
		t.Errorf("within_days 0: %d, want 400", w.Code)
	}
	denied := matterRig(nil, &fakeMatterStore{}, nil, &stubAuthzClient{deny: true})
	if w := call(denied, "gc", http.MethodGet, "/v1/legal-matter-deadlines?legal_entity_id=le-1", nil); w.Code != http.StatusForbidden {
		t.Errorf("denied: %d, want 403", w.Code)
	}
}

func (f *fakeMatterStore) ListMatterAccess(context.Context, string, string) ([]domain.AccessGrant, error) {
	return f.grants, nil
}
