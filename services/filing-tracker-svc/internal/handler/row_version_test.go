package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

type versionPermitStore struct {
	fakePermitStore
	seen     []int64
	conflict bool
}

func (v *versionPermitStore) SurrenderPermit(ctx context.Context, _ string, _ domain.StatusChangeRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	if n, ok := store.ExpectedVersionFrom(ctx); ok {
		v.seen = append(v.seen, n)
	} else {
		v.seen = append(v.seen, 0)
	}
	if v.conflict {
		return nil, &domain.VersionConflictError{Expected: 2, Current: 5}
	}
	p := *v.permit
	p.RowVersion = 6
	return &p, nil
}

func postVersion(t *testing.T, h http.Handler, header, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/permits/prm-1/surrender", strings.NewReader(body))
	req.Header.Set("X-Tenant-Id", "t1")
	req.Header.Set("X-Principal-Id", "p1")
	if header != "" {
		req.Header.Set("X-Expected-Version", header)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestPermit_ExpectedVersion(t *testing.T) {
	f := &versionPermitStore{fakePermitStore: fakePermitStore{permit: livePermit()}}
	h := permitRigStore(f, &recordingAuthz{})
	base := `"reason":"r","effective_on":"2026-06-01"`

	// absent: no version reaches the store, behaviour as before
	if w := postVersion(t, h, "", `{`+base+`}`); w.Code != http.StatusOK || f.seen[0] != 0 || !strings.Contains(w.Body.String(), `"row_version":6`) {
		t.Fatalf("absent: %d %s seen=%v", w.Code, w.Body.String(), f.seen)
	}
	// header and body forms both reach the store
	if w := postVersion(t, h, "5", `{`+base+`}`); w.Code != http.StatusOK || f.seen[1] != 5 {
		t.Fatalf("header: %d %v", w.Code, f.seen)
	}
	if w := postVersion(t, h, "", `{`+base+`,"expected_version":5}`); w.Code != http.StatusOK || f.seen[2] != 5 {
		t.Fatalf("body: %d %v", w.Code, f.seen)
	}
	// malformed: 400 and the store is not reached
	n := len(f.seen)
	for _, c := range []struct{ header, body string }{
		{"0", `{` + base + `}`}, {"-3", `{` + base + `}`}, {"abc", `{` + base + `}`}, {"1.5", `{` + base + `}`},
		{"", `{` + base + `,"expected_version":0}`}, {"", `{` + base + `,"expected_version":"x"}`}, {"", `{` + base + `,"expected_version":2.5}`},
		{"3", `{` + base + `,"expected_version":4}`},
	} {
		w := postVersion(t, h, c.header, c.body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("malformed %+v: %d %s", c, w.Code, w.Body.String())
		}
	}
	if len(f.seen) != n {
		t.Fatalf("a malformed version reached the store")
	}
	// mismatch: 409 version_conflict with the current row_version
	f.conflict = true
	w := postVersion(t, h, "2", `{`+base+`}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"version_conflict"`) || !strings.Contains(w.Body.String(), `"row_version":5`) {
		t.Fatalf("conflict: %d %s", w.Code, w.Body.String())
	}
}

func permitRigStore(ps store.PermitStore, az AuthzClient) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	p := NewPermitHandler(New(newMockStore(), az, zap.NewNop()), ps)
	p.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterPermitRoutes(r, p)
	return r
}

type versionFilingStore struct {
	*mockStore
	seen     int64
	conflict bool
}

func (v *versionFilingStore) Submit(ctx context.Context, id string, req *domain.SubmitFilingRequest, meta store.EventMeta) (*domain.FilingRequirement, error) {
	v.seen, _ = store.ExpectedVersionFrom(ctx)
	if v.conflict {
		return nil, &domain.VersionConflictError{Expected: v.seen, Current: 4}
	}
	return v.mockStore.Submit(ctx, id, req, meta)
}

func TestFiling_ExpectedVersion(t *testing.T) {
	ms := newMockStore()
	ms.items["ftrk-1"] = &domain.FilingRequirement{FilingID: "ftrk-1", LegalEntityID: "le-1", Status: domain.StatusScheduled, DueDate: "2099-01-01", RowVersion: 4}
	vs := &versionFilingStore{mockStore: ms}
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, New(vs, &recordingAuthz{}, zap.NewNop()))
	submit := func(header, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/filing-tracker/requirements/ftrk-1/submit", strings.NewReader(body))
		req.Header.Set("X-Tenant-Id", "t1")
		req.Header.Set("X-Principal-Id", "p1")
		if header != "" {
			req.Header.Set("X-Expected-Version", header)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	if w := submit("", `{"submission_reference":"S1"}`); w.Code != http.StatusOK || vs.seen != 0 {
		t.Fatalf("absent: %d %s seen=%d", w.Code, w.Body.String(), vs.seen)
	}
	ms.items["ftrk-1"].Status = domain.StatusScheduled
	if w := submit("0", `{"submission_reference":"S1"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed: %d", w.Code)
	}
	if w := submit("", `{"submission_reference":"S1","expected_version":"x"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed body: %d", w.Code)
	}
	vs.conflict = true
	w := submit("3", `{"submission_reference":"S1"}`)
	if w.Code != http.StatusConflict || vs.seen != 3 || !strings.Contains(w.Body.String(), `"code":"version_conflict"`) || !strings.Contains(w.Body.String(), `"row_version":4`) {
		t.Fatalf("conflict: %d %s seen=%d", w.Code, w.Body.String(), vs.seen)
	}
}
