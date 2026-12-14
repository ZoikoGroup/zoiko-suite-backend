package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	svcmiddleware "zoiko.io/workforce-console-svc/internal/middleware"
	"zoiko.io/workforce-console-svc/internal/store"
)

type fakeStore struct {
	action     *domain.Action
	receipts   []domain.Receipt
	result     *domain.Result
	err        error
	lastFilter store.ListFilter
	rows       []store.SummaryRow
	transCalls int
}

func (f *fakeStore) RegisterAction(_ context.Context, a *domain.Action, _ store.Meta) (bool, error) {
	return true, f.err
}
func (f *fakeStore) GetAction(context.Context, string) (*domain.Action, error) {
	if f.action == nil {
		return nil, domain.ErrNotFound
	}
	c := *f.action
	return &c, nil
}
func (f *fakeStore) ListActions(_ context.Context, fl store.ListFilter) ([]domain.Action, string, int, error) {
	f.lastFilter = fl
	if f.action == nil {
		return nil, "", 0, f.err
	}
	return []domain.Action{*f.action}, "next", 41, f.err
}
func (f *fakeStore) Summary(context.Context, []string) ([]store.SummaryRow, error) {
	return f.rows, f.err
}
func (f *fakeStore) Assign(context.Context, string, domain.AssignRequest, store.Meta) (*domain.Result, error) {
	return f.result, f.err
}
func (f *fakeStore) Transition(context.Context, string, domain.TransitionRequest, store.Meta) (*domain.Result, error) {
	f.transCalls++
	return f.result, f.err
}
func (f *fakeStore) ListReceipts(context.Context, string, int64, int) ([]domain.Receipt, int64, error) {
	return f.receipts, 0, f.err
}

// fakeAuthz grants everything except the (entity, action) pairs in deny.
type fakeAuthz struct{ deny map[string]bool }

func (a fakeAuthz) CheckAllowed(_ context.Context, _, entity, action string) error {
	if a.deny[entity+"|"+action] || a.deny["*|"+action] {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

func serve(s *fakeStore, az fakeAuthz, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	h := New(s, az, zap.NewNop())
	h.now = func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) }
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	RegisterRoutes(r, h)
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("X-Tenant-Id", "T1")
	req.Header.Set("X-Principal-Id", "ann")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func sample() *domain.Action {
	emp := "11111111-1111-1111-1111-111111111111"
	return &domain.Action{
		ActionID: "a1", TenantID: "T1", LegalEntityID: "E1", ActionType: domain.TypeLeave, SourceService: "leave-absence-svc",
		SourceRef: "req-9", EmployeeID: &emp, Title: "Leave approval", OwnerRole: "Line manager",
		State: domain.StateOpen, PrivacyClass: domain.PrivacyInternal, EvidenceRefs: []string{"vault:1"}, RowVersion: 3, Timezone: "UTC",
	}
}

func code(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return m["error_code"]
}

var idem = map[string]string{"Idempotency-Key": "k1"}

func TestWritesRequireIdempotencyKey(t *testing.T) {
	s := &fakeStore{action: sample()}
	rec := serve(s, fakeAuthz{}, "POST", "/v1/workforce/actions/a1/transition", `{"expected_version":3,"next_state":"IN_PROGRESS"}`, nil)
	if rec.Code != 400 || code(t, rec) != "idempotency_key_required" {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if s.transCalls != 0 {
		t.Fatal("nothing may run without a key")
	}
}

func TestIdentityIsRequired(t *testing.T) {
	rec := serve(&fakeStore{}, fakeAuthz{}, "GET", "/v1/workforce/actions?entity_id=E1", "", map[string]string{"X-Principal-Id": ""})
	if rec.Code != 401 {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestTransitionAuthorizesOnTheActionsEntityAndGrant(t *testing.T) {
	a := sample()
	a.State = domain.StateWaitingReview
	s := &fakeStore{action: a}
	body := `{"expected_version":3,"next_state":"COMPLETED","reason":"ok"}`
	// Completion needs the separate verify grant.
	rec := serve(s, fakeAuthz{deny: map[string]bool{"E1|" + domain.ActionVerify: true}}, "POST", "/v1/workforce/actions/a1/transition", body, idem)
	if rec.Code != 403 || code(t, rec) != "forbidden" || s.transCalls != 0 {
		t.Fatalf("verify grant missing: %d %s calls=%d", rec.Code, rec.Body.String(), s.transCalls)
	}
	// Cancelling is its own grant too; holding the verify grant does not imply it.
	rec = serve(s, fakeAuthz{deny: map[string]bool{"E1|" + domain.ActionCancel: true}}, "POST", "/v1/workforce/actions/a1/transition", `{"expected_version":3,"next_state":"CANCELLED","reason":"x"}`, idem)
	if rec.Code != 403 || s.transCalls != 0 {
		t.Fatalf("cancel grant missing: %d calls=%d", rec.Code, s.transCalls)
	}
	// Authorised on the right entity: the store is called.
	s.result = &domain.Result{Action: *a, Receipt: domain.Receipt{ReceiptID: "r1"}}
	rec = serve(s, fakeAuthz{}, "POST", "/v1/workforce/actions/a1/transition", body, idem)
	if rec.Code != 200 || s.transCalls != 1 {
		t.Fatalf("authorised: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDomainRefusalsMapToStatuses(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrVersionConflict, 409, "version_conflict"},
		{domain.ErrInvalidTransition, 409, "invalid_transition"},
		{domain.ErrTerminal, 409, "action_final"},
		{domain.ErrSeparationOfDuties, 403, "separation_of_duties"},
		{domain.ErrNotAssigned, 403, "not_assigned"},
		{domain.ErrReasonRequired, 422, "reason_required"},
		{domain.ErrEvidenceRequired, 422, "evidence_required"},
		{domain.ErrIdempotencyReuse, 422, "idempotency_key_reuse"},
		{context.DeadlineExceeded, 503, "store_unavailable"},
	}
	for _, c := range cases {
		s := &fakeStore{action: sample(), err: c.err}
		rec := serve(s, fakeAuthz{}, "POST", "/v1/workforce/actions/a1/transition", `{"expected_version":3,"next_state":"IN_PROGRESS"}`, idem)
		if rec.Code != c.status || code(t, rec) != c.code {
			t.Errorf("%v: got %d %s", c.err, rec.Code, rec.Body.String())
		}
	}
}

func TestErrorsNeverEchoStoreText(t *testing.T) {
	s := &fakeStore{action: sample(), err: context.DeadlineExceeded}
	rec := serve(s, fakeAuthz{}, "POST", "/v1/workforce/actions/a1/transition", `{"expected_version":3,"next_state":"IN_PROGRESS"}`, idem)
	if bytes.Contains(rec.Body.Bytes(), []byte("deadline")) {
		t.Fatalf("internal error text leaked: %s", rec.Body.String())
	}
}

func TestUnknownActionIs404(t *testing.T) {
	rec := serve(&fakeStore{}, fakeAuthz{}, "GET", "/v1/workforce/actions/zzz", "", nil)
	if rec.Code != 404 {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestListValidatesAndPaginates(t *testing.T) {
	s := &fakeStore{action: sample()}
	for _, q := range []string{"", "?entity_id=E1&type=NOPE", "?entity_id=E1&state=NOPE", "?entity_id=E1&due_window=soon", "?entity_id=E1&limit=0", "?entity_id=E1&limit=101"} {
		if rec := serve(s, fakeAuthz{}, "GET", "/v1/workforce/actions"+q, "", nil); rec.Code != 400 {
			t.Errorf("%q: got %d", q, rec.Code)
		}
	}
	rec := serve(s, fakeAuthz{}, "GET", "/v1/workforce/actions?entity_id=E1&type=leave&state=open&limit=10&owner=Line+manager", "", nil)
	if rec.Code != 200 {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	var out listResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Total != 41 || out.NextCursor != "next" || len(out.Items) != 1 {
		t.Fatalf("unexpected page: %+v", out)
	}
	if s.lastFilter.Type != "LEAVE" || s.lastFilter.State != "OPEN" || s.lastFilter.Limit != 10 || s.lastFilter.Owner != "Line manager" {
		t.Fatalf("filter not passed through: %+v", s.lastFilter)
	}
}

func TestListRefusesAnUnauthorisedEntity(t *testing.T) { // AT-02
	s := &fakeStore{action: sample()}
	rec := serve(s, fakeAuthz{deny: map[string]bool{"E2|" + domain.ActionView: true}}, "GET", "/v1/workforce/actions?entity_id=E2", "", nil)
	if rec.Code != 403 {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestPrivilegedFieldsAreRedactedWithoutTheGrant(t *testing.T) {
	a := sample()
	a.PrivacyClass = domain.PrivacyPrivileged
	s := &fakeStore{action: a}
	deny := fakeAuthz{deny: map[string]bool{"*|" + domain.ActionViewPrivileged: true}}
	rec := serve(s, deny, "GET", "/v1/workforce/actions?entity_id=E1", "", nil)
	var out listResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	got := out.Items[0]
	if got.Title != restrictedTitle || got.EmployeeID != nil || got.SourceRef != "" || len(got.EvidenceRefs) != 0 || !got.Redacted {
		t.Fatalf("privileged fields leaked: %+v", got)
	}
	rec = serve(s, fakeAuthz{}, "GET", "/v1/workforce/actions?entity_id=E1", "", nil)
	var full listResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &full)
	if full.Items[0].Title != "Leave approval" || full.Items[0].Redacted {
		t.Fatal("a caller with the grant sees the real record")
	}
}

func TestAuditRedactsPrivilegedReasons(t *testing.T) {
	a := sample()
	a.PrivacyClass = domain.PrivacyPrivileged
	reason := "private note"
	s := &fakeStore{action: a, receipts: []domain.Receipt{{Seq: 1, Reason: &reason, EvidenceRef: &reason}}}
	rec := serve(s, fakeAuthz{deny: map[string]bool{"*|" + domain.ActionViewPrivileged: true}}, "GET", "/v1/workforce/actions/a1/audit", "", nil)
	if bytes.Contains(rec.Body.Bytes(), []byte("private note")) {
		t.Fatalf("private reason leaked: %s", rec.Body.String())
	}
}

func TestDetailListsNextStatesWithAuthorization(t *testing.T) {
	a := sample()
	a.State = domain.StateInProgress
	s := &fakeStore{action: a}
	rec := serve(s, fakeAuthz{deny: map[string]bool{"E1|" + domain.ActionCancel: true}}, "GET", "/v1/workforce/actions/a1", "", nil)
	var out detailResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	got := map[domain.State]bool{}
	for _, p := range out.Permitted {
		got[p.NextState] = p.Authorized
	}
	if len(got) != 3 || !got[domain.StateWaitingReview] || !got[domain.StateBlocked] || got[domain.StateCancelled] {
		t.Fatalf("permitted_actions wrong: %+v", out.Permitted)
	}
}

func TestSummaryChecksEveryEntityAndSupportsETag(t *testing.T) {
	s := &fakeStore{rows: []store.SummaryRow{
		{LegalEntityID: "E1", ActionType: "LEAVE", State: "OPEN", Count: 4, Overdue: 1},
		{LegalEntityID: "E1", ActionType: "HR_CASE", State: "BLOCKED", Count: 2, Overdue: 2},
	}}
	if rec := serve(s, fakeAuthz{}, "GET", "/v1/workforce/summary", "", nil); rec.Code != 400 {
		t.Fatalf("entity_ids required: %d", rec.Code)
	}
	// One forbidden entity refuses the whole request; it is never dropped.
	deny := fakeAuthz{deny: map[string]bool{"E2|" + domain.ActionView: true}}
	if rec := serve(s, deny, "GET", "/v1/workforce/summary?entity_ids=E1,E2", "", nil); rec.Code != 403 {
		t.Fatalf("a forbidden entity must refuse: %d", rec.Code)
	}
	rec := serve(s, fakeAuthz{}, "GET", "/v1/workforce/summary?entity_ids=E1", "", nil)
	var out summaryResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out.Total != 6 || out.Overdue != 3 || out.ByState["BLOCKED"] != 2 || out.ByType["LEAVE"] != 4 || out.AsOf.IsZero() {
		t.Fatalf("summary: %d %+v", rec.Code, out)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	rec = serve(s, fakeAuthz{}, "GET", "/v1/workforce/summary?entity_ids=E1", "", map[string]string{"If-None-Match": etag})
	if rec.Code != 304 {
		t.Fatalf("unchanged data must be 304, got %d", rec.Code)
	}
	s.rows[0].Count = 5
	rec = serve(s, fakeAuthz{}, "GET", "/v1/workforce/summary?entity_ids=E1", "", map[string]string{"If-None-Match": etag})
	if rec.Code != 200 {
		t.Fatalf("changed data must not be 304, got %d", rec.Code)
	}
}

func TestRegisterValidation(t *testing.T) {
	ok := `{"legal_entity_id":"E1","action_type":"LEAVE","source_service":"leave-absence-svc","source_ref":"r1","title":"t","owner_role":"Line manager"}`
	s := &fakeStore{}
	if rec := serve(s, fakeAuthz{}, "POST", "/v1/workforce/actions", ok, idem); rec.Code != 201 {
		t.Fatalf("valid: %d %s", rec.Code, rec.Body.String())
	}
	bad := map[string]string{
		"type":     `{"legal_entity_id":"E1","action_type":"X","source_service":"s","source_ref":"r","title":"t","owner_role":"o"}`,
		"missing":  `{"legal_entity_id":"E1","action_type":"LEAVE"}`,
		"zone":     `{"legal_entity_id":"E1","action_type":"LEAVE","source_service":"s","source_ref":"r","title":"t","owner_role":"o","timezone":"Mars/Base"}`,
		"due":      `{"legal_entity_id":"E1","action_type":"LEAVE","source_service":"s","source_ref":"r","title":"t","owner_role":"o","due_at":"tomorrow"}`,
		"privacy":  `{"legal_entity_id":"E1","action_type":"LEAVE","source_service":"s","source_ref":"r","title":"t","owner_role":"o","privacy_class":"SECRET"}`,
		"employee": `{"legal_entity_id":"E1","action_type":"LEAVE","source_service":"s","source_ref":"r","title":"t","owner_role":"o","employee_id":"nope"}`,
	}
	for name, body := range bad {
		if rec := serve(s, fakeAuthz{}, "POST", "/v1/workforce/actions", body, idem); rec.Code != 400 {
			t.Errorf("%s: got %d", name, rec.Code)
		}
	}
	// Registering needs its own grant on the target entity.
	rec := serve(s, fakeAuthz{deny: map[string]bool{"E1|" + domain.ActionRegister: true}}, "POST", "/v1/workforce/actions", ok, idem)
	if rec.Code != 403 {
		t.Fatalf("register grant: %d", rec.Code)
	}
}

func TestAuthzOutageFailsClosed(t *testing.T) {
	s := &fakeStore{action: sample()}
	h := New(s, outage{}, zap.NewNop())
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	RegisterRoutes(r, h)
	req := httptest.NewRequest("GET", "/v1/workforce/actions?entity_id=E1", nil)
	req.Header.Set("X-Tenant-Id", "T1")
	req.Header.Set("X-Principal-Id", "ann")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("an authorization outage must refuse, got %d", rec.Code)
	}
}

type outage struct{}

func (outage) CheckAllowed(context.Context, string, string, string) error {
	return domain.ErrAuthzServiceUnavailable
}

var _ = http.StatusOK
