package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	svcmiddleware "zoiko.io/workforce-console-svc/internal/middleware"
	"zoiko.io/workforce-console-svc/internal/store"
)

type fakeHandoffs struct {
	handoff *domain.Handoff
	err     error
	filter  store.HandoffFilter
	acks    int
}

func (f *fakeHandoffs) CreateHandoff(context.Context, domain.CreateHandoffRequest, store.Meta) (*domain.HandoffResult, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &domain.HandoffResult{Handoff: *f.handoff}, nil
}
func (f *fakeHandoffs) GetHandoff(context.Context, string) (*domain.Handoff, error) {
	if f.handoff == nil {
		return nil, domain.ErrHandoffNotFound
	}
	c := *f.handoff
	return &c, nil
}
func (f *fakeHandoffs) ListHandoffs(_ context.Context, fl store.HandoffFilter) ([]domain.Handoff, error) {
	f.filter = fl
	if f.handoff == nil {
		return nil, f.err
	}
	return []domain.Handoff{*f.handoff}, f.err
}
func (f *fakeHandoffs) Acknowledge(context.Context, string, domain.AcknowledgeRequest, store.Meta) (*domain.HandoffResult, error) {
	f.acks++
	if f.err != nil {
		return nil, f.err
	}
	return &domain.HandoffResult{Handoff: *f.handoff}, nil
}
func (f *fakeHandoffs) RetryHandoff(context.Context, string, domain.RetryRequest, store.Meta) (*domain.HandoffResult, error) {
	return &domain.HandoffResult{Handoff: *f.handoff}, f.err
}
func (f *fakeHandoffs) ListHandoffReceipts(context.Context, string, int64, int) ([]domain.HandoffReceipt, int64, error) {
	return nil, 0, f.err
}

func sampleHandoff(class domain.PrivacyClass) *domain.Handoff {
	emp := "11111111-1111-4111-8111-111111111111"
	return &domain.Handoff{
		HandoffID: "h1", TenantID: "T1", LegalEntityID: "E1", ActionID: "a1", ActionType: domain.TypeOnboarding,
		EmployeeID: &emp, Destination: domain.DestinationPayroll, State: domain.HandoffPending, Attempts: 1,
		RequestedBy: "ann", PrivacyClass: class, RowVersion: 1,
	}
}

func serveHandoff(hs *fakeHandoffs, st *fakeStore, az fakeAuthz, method, path, body string) *httptest.ResponseRecorder {
	h := New(st, az, zap.NewNop()).WithHandoffs(hs)
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	RegisterRoutes(r, h)
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("X-Tenant-Id", "T1")
	req.Header.Set("X-Principal-Id", "ann")
	req.Header.Set("Idempotency-Key", "k1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestHandoffRoutesAbsentWithoutAStore(t *testing.T) {
	h := New(&fakeStore{}, fakeAuthz{}, zap.NewNop())
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	RegisterRoutes(r, h)
	req := httptest.NewRequest("GET", "/v1/workforce/handoffs?entity_id=E1", nil)
	req.Header.Set("X-Tenant-Id", "T1")
	req.Header.Set("X-Principal-Id", "ann")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("a handler without handoffs must not serve them: %d", rec.Code)
	}
}

func TestPrivilegedHandoffHidesTheEmployeeLinkUnlessGranted(t *testing.T) {
	hs := &fakeHandoffs{handoff: sampleHandoff(domain.PrivacyPrivileged)}
	for _, tc := range []struct {
		name    string
		deny    map[string]bool
		visible bool
	}{
		{"without the privileged grant", map[string]bool{"E1|" + domain.ActionViewPrivileged: true}, false},
		{"with the privileged grant", nil, true},
	} {
		rec := serveHandoff(hs, &fakeStore{}, fakeAuthz{deny: tc.deny}, "GET", "/v1/workforce/handoffs/h1", "")
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		var got domain.Handoff
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if (got.EmployeeID != nil) != tc.visible || got.Redacted == tc.visible {
			t.Errorf("%s: employee visible=%v redacted=%v", tc.name, got.EmployeeID != nil, got.Redacted)
		}
	}
	// An internal handoff is never redacted.
	hs.handoff = sampleHandoff(domain.PrivacyInternal)
	rec := serveHandoff(hs, &fakeStore{}, fakeAuthz{deny: map[string]bool{"E1|" + domain.ActionViewPrivileged: true}}, "GET", "/v1/workforce/handoffs/h1", "")
	var got domain.Handoff
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.EmployeeID == nil || got.Redacted {
		t.Fatal("internal handoffs are not redacted")
	}
}

func TestHandoffListNeedsEntityAndKnownState(t *testing.T) {
	hs := &fakeHandoffs{handoff: sampleHandoff(domain.PrivacyInternal)}
	if rec := serveHandoff(hs, &fakeStore{}, fakeAuthz{}, "GET", "/v1/workforce/handoffs", ""); rec.Code != 400 || code(t, rec) != "missing_fields" {
		t.Fatalf("no entity: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveHandoff(hs, &fakeStore{}, fakeAuthz{}, "GET", "/v1/workforce/handoffs?entity_id=E1&state=DONE", ""); rec.Code != 400 || code(t, rec) != "invalid_state" {
		t.Fatalf("bad state: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveHandoff(hs, &fakeStore{}, fakeAuthz{deny: map[string]bool{"E1|" + domain.ActionHandoffView: true}}, "GET", "/v1/workforce/handoffs?entity_id=E1", ""); rec.Code != 403 {
		t.Fatalf("no view grant: %d", rec.Code)
	}
	rec := serveHandoff(hs, &fakeStore{}, fakeAuthz{}, "GET", "/v1/workforce/handoffs?entity_id=E1&state=pending&action_id=a1", "")
	if rec.Code != 200 || hs.filter.State != domain.HandoffPending || hs.filter.ActionID != "a1" || hs.filter.EntityID != "E1" {
		t.Fatalf("filter not passed: %d %+v", rec.Code, hs.filter)
	}
}

func TestAcknowledgeIsCheckedBeforeTheStoreIsTouched(t *testing.T) {
	hs := &fakeHandoffs{handoff: sampleHandoff(domain.PrivacyInternal)}
	deny := fakeAuthz{deny: map[string]bool{"E1|" + domain.ActionHandoffAcknowledge: true}}
	rec := serveHandoff(hs, &fakeStore{}, deny, "POST", "/v1/workforce/handoffs/h1/acknowledge", `{"expected_version":1,"outcome":"ACCEPTED"}`)
	if rec.Code != 403 || hs.acks != 0 {
		t.Fatalf("an unauthorised answer must never reach the store: %d acks=%d", rec.Code, hs.acks)
	}
	// A malformed answer is refused before authorization or the store.
	rec = serveHandoff(hs, &fakeStore{}, fakeAuthz{}, "POST", "/v1/workforce/handoffs/h1/acknowledge", `{"expected_version":1,"outcome":"REJECTED","reason_code":"free text here"}`)
	if rec.Code != 400 || code(t, rec) != "invalid_acknowledgement" || hs.acks != 0 {
		t.Fatalf("free-text reason: %d %s acks=%d", rec.Code, rec.Body.String(), hs.acks)
	}
	rec = serveHandoff(hs, &fakeStore{}, fakeAuthz{}, "POST", "/v1/workforce/handoffs/h1/acknowledge", `{"expected_version":1,"outcome":"accepted"}`)
	if rec.Code != 200 || hs.acks != 1 {
		t.Fatalf("a valid answer is accepted (outcome is case-insensitive): %d %s", rec.Code, rec.Body.String())
	}
}

func TestHandoffRefusalsMapToTheirStatus(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrActionNotCompleted, 409, "action_not_completed"},
		{domain.ErrHandoffExists, 409, "handoff_exists"},
		{domain.ErrVersionConflict, 409, "version_conflict"},
		{domain.ErrHandoffTransition, 409, "handoff_invalid_transition"},
		{domain.ErrSelfAcknowledge, 403, "separation_of_duties"},
		{domain.ErrNotHandoffType, 422, "not_handoff_type"},
		{domain.ErrNoEmployeeLink, 422, "no_employee_link"},
		{domain.ErrSourceEventMismatch, 422, "source_event_mismatch"},
		{domain.ErrIdempotencyReuse, 422, "idempotency_key_reuse"},
		{domain.ErrHandoffNotFound, 404, "handoff_not_found"},
	} {
		hs := &fakeHandoffs{handoff: sampleHandoff(domain.PrivacyInternal), err: tc.err}
		st := &fakeStore{action: sample()}
		rec := serveHandoff(hs, st, fakeAuthz{}, "POST", "/v1/workforce/handoffs", `{"action_id":"a1","destination":"PAYROLL","version":3}`)
		if rec.Code != tc.status || code(t, rec) != tc.code {
			t.Errorf("%v: got %d %s, want %d %s", tc.err, rec.Code, rec.Body.String(), tc.status, tc.code)
		}
		if strings.Contains(rec.Body.String(), "11111111") {
			t.Errorf("%v: an error body must not carry record content", tc.err)
		}
	}
}
