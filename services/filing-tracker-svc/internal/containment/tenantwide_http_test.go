package containment_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/middleware"
)

// fakeBackend records what the API asked of it; it never touches a database.
type fakeBackend struct {
	calls []string
	err   error
}

func (f *fakeBackend) sw() *containment.TenantSwitch {
	return &containment.TenantSwitch{TenantSwitchID: "tcsw-1", TenantID: "t1", Status: containment.StatusProposed, RowVersion: 1}
}
func (f *fakeBackend) rec(n string) (*containment.TenantSwitch, error) {
	f.calls = append(f.calls, n)
	if f.err != nil {
		return nil, f.err
	}
	return f.sw(), nil
}
func (f *fakeBackend) TenantPropose(context.Context, containment.TenantProposeRequest, containment.Audit) (*containment.TenantSwitch, error) {
	return f.rec("propose")
}
func (f *fakeBackend) TenantApprove(context.Context, string, int64, string, containment.Audit) (*containment.TenantSwitch, error) {
	return f.rec("approve")
}
func (f *fakeBackend) TenantCancel(context.Context, string, int64, containment.Audit) (*containment.TenantSwitch, error) {
	return f.rec("cancel")
}
func (f *fakeBackend) TenantReview(context.Context, string, int64, string, string, containment.Audit) (*containment.TenantSwitch, error) {
	return f.rec("review")
}
func (f *fakeBackend) TenantRestoreApprove(context.Context, string, int64, string, containment.Audit) (*containment.TenantSwitch, error) {
	return f.rec("restore-approve")
}
func (f *fakeBackend) TenantRestore(context.Context, string, int64, string, string, containment.Audit) (*containment.TenantSwitch, error) {
	return f.rec("restore")
}
func (f *fakeBackend) TenantGet(context.Context, string) (*containment.TenantSwitch, error) {
	return f.rec("get")
}
func (f *fakeBackend) TenantList(context.Context) ([]containment.TenantSwitch, error) {
	_, err := f.rec("list")
	return nil, err
}
func (f *fakeBackend) TenantHistory(context.Context, string) ([]containment.TenantAuditEntry, error) {
	_, err := f.rec("history")
	return nil, err
}

func tenantRouter(api *containment.TenantAPI) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	containment.TenantRoutes(r, api)
	return r
}

func call(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("X-Tenant-Id", "t1")
	req.Header.Set("X-Principal-Id", "p1")
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestTenantAPI_EachRouteAuthorizesItsOwnAction_OnTheTenant(t *testing.T) {
	type route struct{ method, path, body, action, call string }
	v := `{"expected_version":1,"confirm_tenant_id":"t1"}`
	routes := []route{
		{"POST", "/v1/tenant-containment", `{"incident_ref":"INC-1","purpose":"long enough purpose","confirm_tenant_id":"t1"}`, containment.ActionTenantRequest, "propose"},
		{"GET", "/v1/tenant-containment", "", containment.ActionTenantRead, "list"},
		{"GET", "/v1/tenant-containment/tcsw-1", "", containment.ActionTenantRead, "get"},
		{"GET", "/v1/tenant-containment/tcsw-1/history", "", containment.ActionTenantRead, "get"},
		{"POST", "/v1/tenant-containment/tcsw-1/approve", v, containment.ActionTenantApprove, "approve"},
		{"POST", "/v1/tenant-containment/tcsw-1/cancel", `{"expected_version":1}`, containment.ActionTenantRequest, "cancel"},
		{"POST", "/v1/tenant-containment/tcsw-1/review", `{"expected_version":1,"evidence_ref":"e","review_ref":"r"}`, containment.ActionTenantReview, "review"},
		{"POST", "/v1/tenant-containment/tcsw-1/restore-approve", v, containment.ActionTenantRestoreApprove, "restore-approve"},
		{"POST", "/v1/tenant-containment/tcsw-1/restore", `{"expected_version":1,"confirm_tenant_id":"t1","reconciliation_ref":"x"}`, containment.ActionTenantRestore, "restore"},
	}
	want := map[string]string{
		"CONTAINMENT_TENANT_WIDE_REQUEST": "", "CONTAINMENT_TENANT_WIDE_APPROVE": "", "CONTAINMENT_TENANT_WIDE_REVIEW": "",
		"CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE": "", "CONTAINMENT_TENANT_WIDE_RESTORE": "", "CONTAINMENT_TENANT_WIDE_READ": "",
	}
	for _, rt := range routes {
		var gotAction, gotScope, gotPrincipal string
		fb := &fakeBackend{}
		api := &containment.TenantAPI{Backend: fb, Authorize: func(_ context.Context, p, scope, a string) error {
			gotPrincipal, gotScope, gotAction = p, scope, a
			return nil
		}}
		w := call(tenantRouter(api), rt.method, rt.path, rt.body, nil)
		if w.Code != 200 && w.Code != 201 {
			t.Fatalf("%s %s: %d %s", rt.method, rt.path, w.Code, w.Body.String())
		}
		if gotAction != rt.action || gotScope != "t1" || gotPrincipal != "p1" {
			t.Fatalf("%s %s authorized %q on %q for %q, want %q on the tenant", rt.method, rt.path, gotAction, gotScope, gotPrincipal, rt.action)
		}
		delete(want, rt.action)
	}
	if len(want) != 0 {
		t.Fatalf("actions never exercised: %v", want)
	}
}

func TestTenantAPI_FailsClosed(t *testing.T) {
	body := `{"expected_version":1,"confirm_tenant_id":"t1"}`
	paths := []struct{ method, path string }{
		{"POST", "/v1/tenant-containment/tcsw-1/approve"}, {"POST", "/v1/tenant-containment/tcsw-1/restore-approve"},
		{"POST", "/v1/tenant-containment/tcsw-1/restore"}, {"GET", "/v1/tenant-containment"},
	}
	for name, tc := range map[string]struct {
		authErr error
		want    int
	}{
		"denied":      {containment.ErrDenied, 403},
		"authz down":  {errors.New("connection refused"), 503},
		"wrapped err": {errors.New("timeout"), 503},
	} {
		for _, p := range paths {
			fb := &fakeBackend{}
			api := &containment.TenantAPI{Backend: fb, Authorize: func(context.Context, string, string, string) error { return tc.authErr }}
			w := call(tenantRouter(api), p.method, p.path, body, nil)
			if w.Code != tc.want || len(fb.calls) != 0 {
				t.Fatalf("%s %s %s: status %d (want %d), backend calls %v", name, p.method, p.path, w.Code, tc.want, fb.calls)
			}
		}
	}
	// unwired API: unavailable, never a success
	for _, api := range []*containment.TenantAPI{nil, {}, {Backend: &fakeBackend{}}, {Authorize: func(context.Context, string, string, string) error { return nil }}} {
		w := call(tenantRouter(api), "POST", "/v1/tenant-containment/tcsw-1/restore", body, nil)
		if w.Code != 503 {
			t.Fatalf("unwired API answered %d", w.Code)
		}
	}
	ok := &containment.TenantAPI{Backend: &fakeBackend{}, Authorize: func(context.Context, string, string, string) error { return nil }}
	if w := call(tenantRouter(ok), "GET", "/v1/tenant-containment", "", map[string]string{"X-Principal-Id": ""}); w.Code != 401 {
		t.Fatalf("no principal: %d", w.Code)
	}
	if w := call(tenantRouter(ok), "GET", "/v1/tenant-containment", "", map[string]string{"X-Tenant-Id": ""}); w.Code != 401 {
		t.Fatalf("no tenant: %d", w.Code)
	}
}

func TestTenantAPI_ExpectedVersionMandatory_UnknownFieldsRefused_ErrorsMapped(t *testing.T) {
	fb := &fakeBackend{}
	api := &containment.TenantAPI{Backend: fb, Authorize: func(context.Context, string, string, string) error { return nil }}
	h := tenantRouter(api)
	w := call(h, "POST", "/v1/tenant-containment/tcsw-1/approve", `{"confirm_tenant_id":"t1"}`, nil)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	if w.Code != 428 || m["code"] != "expected_version_required" || len(fb.calls) != 0 {
		t.Fatalf("missing version: %d %s", w.Code, w.Body.String())
	}
	if w := call(h, "POST", "/v1/tenant-containment/tcsw-1/approve", `{"expected_version":1,"confirm_tenant_id":"t1","extra":1}`, nil); w.Code != 400 {
		t.Fatalf("unknown field: %d", w.Code)
	}
	for err, want := range map[error]int{
		containment.ErrSelfApproval: 403, containment.ErrTenantIndependent: 403, containment.ErrTenantConfirm: 422, containment.ErrTenantNotFound: 404,
		containment.ErrTenantAlreadyOpen: 409, containment.ErrTenantRestoreReq: 422, containment.ErrInvalidState: 409,
		&containment.ConflictError{Expected: 1, Current: 2}: 409, errors.New("db down"): 503,
	} {
		fb.err = err
		if w := call(h, "POST", "/v1/tenant-containment/tcsw-1/restore", `{"expected_version":1,"confirm_tenant_id":"t1","reconciliation_ref":"r"}`, nil); w.Code != want {
			t.Fatalf("%v mapped to %d, want %d", err, w.Code, want)
		}
	}
}

type fixedGuard struct{ err error }

func (g fixedGuard) Check(context.Context, string, containment.CommandClass) error { return g.err }

func TestRefuse_TenantWideAnswers423WithScope_EntityAnswerUnchanged(t *testing.T) {
	var m map[string]string
	w := httptest.NewRecorder()
	if !containment.Refuse(w, context.Background(), fixedGuard{&containment.ContainedError{SwitchID: "tcsw-9", Class: containment.ClassPermitEvidenceVerification, Scope: containment.ScopeTenantWide}}, "le-1", containment.ClassPermitEvidenceVerification) {
		t.Fatal("tenant-wide containment did not refuse")
	}
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	if w.Code != 423 || m["code"] != "containment_active" || m["scope"] != "TENANT_WIDE" || m["tenant_switch_id"] != "tcsw-9" || m["command_class"] != string(containment.ClassPermitEvidenceVerification) {
		t.Fatalf("tenant-wide refusal: %d %v", w.Code, m)
	}
	// per-entity refusal keeps exactly its previous body
	w = httptest.NewRecorder()
	containment.Refuse(w, context.Background(), fixedGuard{&containment.ContainedError{SwitchID: "csw-1", Class: containment.ClassPermitEvidenceVerification}}, "le-1", containment.ClassPermitEvidenceVerification)
	m = nil
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	if w.Code != 423 || m["code"] != "containment_active" || m["switch_id"] != "csw-1" || m["command_class"] != string(containment.ClassPermitEvidenceVerification) || len(m) != 4 {
		t.Fatalf("per-entity refusal changed: %d %v", w.Code, m)
	}
	// unreadable: 503, nil guard: 503
	for _, g := range []containment.Guard{fixedGuard{errors.New("db")}, fixedGuard{containment.ErrUnavailable}, nil} {
		w = httptest.NewRecorder()
		if !containment.Refuse(w, context.Background(), g, "le-1", containment.ClassPermitEvidenceVerification) || w.Code != 503 {
			t.Fatalf("unavailable guard answered %d", w.Code)
		}
	}
	w = httptest.NewRecorder()
	if containment.Refuse(w, context.Background(), fixedGuard{nil}, "le-1", containment.ClassPermitEvidenceVerification) {
		t.Fatal("a clean guard refused")
	}
}
