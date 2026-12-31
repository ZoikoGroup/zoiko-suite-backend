package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/authz"
	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// fakePermitStore implements only what these tests reach; anything else panics through the nil embedded interface.
type fakePermitStore struct {
	store.PermitStore
	permit  *domain.Permit
	created *domain.Permit
	filter  store.PermitFilter
	called  []string
}

func (f *fakePermitStore) GetPermit(context.Context, string, string) (*domain.Permit, error) {
	if f.permit == nil {
		return nil, domain.ErrPermitNotFound
	}
	return f.permit, nil
}
func (f *fakePermitStore) GetPermitDetail(context.Context, string, string) (*domain.PermitDetail, error) {
	return &domain.PermitDetail{Permit: *f.permit}, nil
}
func (f *fakePermitStore) CreatePermit(_ context.Context, p *domain.Permit, _ store.EventMeta) error {
	p.PermitID = "prm-1"
	f.created = p
	return nil
}
func (f *fakePermitStore) ListPermits(_ context.Context, fl store.PermitFilter) ([]domain.Permit, error) {
	f.filter = fl
	return []domain.Permit{}, nil
}
func (f *fakePermitStore) RevokePermit(_ context.Context, _ string, _ domain.StatusChangeRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	f.called = append(f.called, "revoke")
	return f.permit, nil
}
func (f *fakePermitStore) SurrenderPermit(_ context.Context, _ string, _ domain.StatusChangeRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	f.called = append(f.called, "surrender")
	return nil, domain.ErrPermitWrongStatus
}
func (f *fakePermitStore) SuspendPermit(_ context.Context, _ string, _ domain.StatusChangeRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	f.called = append(f.called, "suspend")
	return nil, domain.ErrPermitWrongStatus
}
func (f *fakePermitStore) RenewPermit(_ context.Context, _ string, _ domain.RenewRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	return nil, domain.ErrPermitRenewalNotExtend
}

func permitRig(f *fakePermitStore, az AuthzClient) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	p := NewPermitHandler(New(newMockStore(), az, zap.NewNop()).WithContainmentGuard(allowGuard{}), f)
	p.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterPermitRoutes(r, p)
	return r
}

func livePermit() *domain.Permit {
	return &domain.Permit{PermitID: "prm-1", LegalEntityID: "le-1", Status: domain.PermitActive}
}

func TestPermit_CreateAndValidation(t *testing.T) {
	f := &fakePermitStore{}
	az := &recordingAuthz{}
	h := permitRig(f, az)
	body := `{"legal_entity_id":"le-1","permit_type":"OPERATING_PERMIT","title":"Site","authority":"City Council","jurisdiction_id":"GB"}`
	if w := do(t, h, http.MethodPost, "/v1/permits", "p1", body); w.Code != http.StatusCreated || f.created == nil || f.created.Status != "" {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if len(az.actions) != 1 || az.actions[0] != ActionPermitCreate || az.scopes[0] != "le-1" {
		t.Errorf("authorization asked: %v %v", az.actions, az.scopes)
	}
	f.created = nil
	if w := do(t, h, http.MethodPost, "/v1/permits", "p1", `{"legal_entity_id":"le-1","permit_type":"OPERATING_PERMIT","title":"Site"}`); w.Code != http.StatusBadRequest || f.created != nil {
		t.Errorf("a permit with no authority was accepted: %d", w.Code)
	}
}

func TestPermit_ActionsPrincipalAndFailClosed(t *testing.T) {
	f := &fakePermitStore{permit: livePermit()}
	az := &recordingAuthz{}
	h := permitRig(f, az)
	// revoke and suspend have no direct path (maker-checker, L13): surrender (TERMINATE) and withdraw (STATUS_CHANGE) do
	do(t, h, http.MethodPost, "/v1/permits/prm-1/surrender", "p1", `{"reason":"authority notice"}`)
	do(t, h, http.MethodPost, "/v1/permits/prm-1/withdraw", "p1", `{"reason":"inspection"}`)
	do(t, h, http.MethodGet, "/v1/permits/prm-1", "p1", "")
	want := []string{ActionPermitTerminate, ActionPermitStatusChange, ActionPermitRead}
	for i, a := range want {
		if i >= len(az.actions) || az.actions[i] != a {
			t.Fatalf("actions %v, want %v: revoking must need the HIGH-risk terminate action, not the status one", az.actions, want)
		}
	}
	if w := do(t, h, http.MethodGet, "/v1/permits/prm-1", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no principal: %d", w.Code)
	}
	f.called = nil
	deny := permitRig(f, &recordingAuthz{err: authz.ErrAuthorizationDenied})
	if w := do(t, deny, http.MethodPost, "/v1/permits/prm-1/surrender", "p1", `{"reason":"x"}`); w.Code != http.StatusForbidden || len(f.called) != 0 {
		t.Errorf("denied revoke: %d called=%v", w.Code, f.called)
	}
	down := permitRig(f, &recordingAuthz{err: errors.New("down")})
	if w := do(t, down, http.MethodGet, "/v1/permits/prm-1", "p1", ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("authorization down must fail closed: %d", w.Code)
	}
	if w := do(t, permitRig(&fakePermitStore{}, &recordingAuthz{}), http.MethodGet, "/v1/permits/nope", "p1", ""); w.Code != http.StatusNotFound {
		t.Errorf("missing permit: %d", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/surrender", "p1", `{}`); w.Code != http.StatusBadRequest {
		t.Errorf("revocation without a reason: %d", w.Code)
	}
}

func TestPermit_ErrorMapping(t *testing.T) {
	f := &fakePermitStore{permit: livePermit()}
	h := permitRig(f, &recordingAuthz{})
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/surrender", "p1", `{"reason":"r"}`); w.Code != http.StatusConflict {
		t.Errorf("wrong-status step: %d, want 409", w.Code)
	}
	w := do(t, h, http.MethodPost, "/v1/permits/prm-1/renew", "p1", `{"new_expires_on":"2020-01-01","evidence_ref":"e"}`)
	if w.Code != http.StatusUnprocessableEntity || code(t, w) != "invalid_renewal" {
		t.Errorf("renewal that does not extend: %d %s", w.Code, w.Body.String())
	}
}

func TestPermit_ListParameters(t *testing.T) {
	f := &fakePermitStore{}
	h := permitRig(f, &recordingAuthz{})
	if w := do(t, h, http.MethodGet, "/v1/permits", "p1", ""); w.Code != http.StatusBadRequest {
		t.Errorf("list without an entity: %d", w.Code)
	}
	if w := do(t, h, http.MethodGet, "/v1/permits?legal_entity_id=le&expiring_within_days=abc", "p1", ""); w.Code != http.StatusBadRequest {
		t.Errorf("bad window: %d", w.Code)
	}
	if w := do(t, h, http.MethodGet, "/v1/permits?legal_entity_id=le&status=EXPIRED&permit_type=ENVIRONMENTAL&jurisdiction_id=GB&expiring_within_days=45", "p1", ""); w.Code != http.StatusOK ||
		f.filter.Status != "EXPIRED" || f.filter.PermitType != "ENVIRONMENTAL" || f.filter.JurisdictionID != "GB" || f.filter.ExpiringWithinDays != 45 || f.filter.Today != "2026-06-01" {
		t.Errorf("filter: %d %+v", w.Code, f.filter)
	}
	if w := do(t, h, http.MethodGet, "/v1/permit-conditions", "p1", ""); w.Code != http.StatusBadRequest {
		t.Errorf("conditions without an entity: %d", w.Code)
	}
}

func (f *fakePermitStore) WithdrawPermit(_ context.Context, _ string, _ domain.StatusChangeRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	f.called = append(f.called, "withdraw")
	return f.permit, nil
}
func (f *fakePermitStore) AddPermitScopeItem(_ context.Context, _ string, r domain.AddScopeItemRequest, _ string, _ store.EventMeta) (*domain.PermitScopeItem, error) {
	f.called = append(f.called, "scope-add:"+r.Kind)
	return &domain.PermitScopeItem{ScopeID: "psc-1", Kind: r.Kind, Value: r.Value}, nil
}
func (f *fakePermitStore) EndPermitScopeItem(_ context.Context, _, _ string, _ domain.EndScopeItemRequest, _ string, _ store.EventMeta) (*domain.PermitScopeItem, error) {
	return nil, domain.ErrPermitScopeEnded
}
func (f *fakePermitStore) ListPermitScope(context.Context, string) ([]domain.PermitScopeItem, error) {
	return []domain.PermitScopeItem{{ScopeID: "psc-1", Kind: "SITE", Value: "Plant 1"}}, nil
}

func TestPermit_WithdrawAndScopeRoutes(t *testing.T) {
	f := &fakePermitStore{permit: &domain.Permit{PermitID: "prm-1", LegalEntityID: "le-1", Status: domain.PermitApplied}}
	az := &recordingAuthz{}
	h := permitRig(f, az)
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/withdraw", "p1", `{"reason":"no longer needed"}`); w.Code != http.StatusOK {
		t.Fatalf("withdraw: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/withdraw", "p1", `{}`); w.Code != http.StatusBadRequest {
		t.Errorf("withdraw without a reason: %d, want 400", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/scope", "p1", `{"kind":"SITE","value":"Plant 1"}`); w.Code != http.StatusCreated {
		t.Fatalf("add scope: %d %s", w.Code, w.Body.String())
	}
	for name, body := range map[string]string{"unknown kind": `{"kind":"PLANET","value":"x"}`, "no value": `{"kind":"SITE","value":" "}`} {
		if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/scope", "p1", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}
	if w := do(t, h, http.MethodGet, "/v1/permits/prm-1/scope", "p1", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"authority_verified":false`) {
		t.Errorf("list scope: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/scope/psc-1/end", "p1", `{"reason":"closed"}`); w.Code != http.StatusConflict {
		t.Errorf("ending an ended item: %d, want 409", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/scope/psc-1/end", "p1", `{}`); w.Code != http.StatusBadRequest {
		t.Errorf("ending scope without a reason: %d, want 400", w.Code)
	}
	want := []string{ActionPermitStatusChange, ActionPermitUpdate, ActionPermitRead, ActionPermitUpdate}
	got := az.actions
	for i, a := range want {
		if i >= len(got) || got[i] != a {
			t.Fatalf("actions %v: withdraw needs the status action and scope changes the update action, reads the read action", got)
		}
	}
	deny := permitRig(f, &recordingAuthz{err: authz.ErrAuthorizationDenied})
	f.called = nil
	if w := do(t, deny, http.MethodPost, "/v1/permits/prm-1/scope", "p1", `{"kind":"SITE","value":"x"}`); w.Code != http.StatusForbidden || len(f.called) != 0 {
		t.Errorf("denied scope add: %d called=%v", w.Code, f.called)
	}
}

func (f *fakePermitStore) SubmitPermitApplication(_ context.Context, _ string, _ domain.SubmitApplicationRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	f.called = append(f.called, "submit")
	return f.permit, nil
}
func (f *fakePermitStore) RecordPermitExpiry(_ context.Context, _ string, _ domain.RecordExpiryRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	f.called = append(f.called, "expiry")
	return f.permit, nil
}

func TestPermit_SubmitAndRecordExpiryRoutes(t *testing.T) {
	f := &fakePermitStore{permit: &domain.Permit{PermitID: "prm-1", LegalEntityID: "le-1", Status: domain.PermitApplied}}
	az := &recordingAuthz{}
	h := permitRig(f, az)
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/submit", "p1", `{"submission_ref":"EA/1"}`); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/submit", "p1", `{}`); w.Code != http.StatusBadRequest {
		t.Errorf("submit without the authority's reference: %d, want 400", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/expiry", "p1", `{"evidence_ref":"notice-1"}`); w.Code != http.StatusOK {
		t.Fatalf("expiry: %d %s", w.Code, w.Body.String())
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/expiry", "p1", `{"reason":"x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("expiry without the authority's evidence: %d, want 400", w.Code)
	}
	want := []string{ActionPermitStatusChange, ActionPermitTerminate}
	for i, a := range want {
		if i >= len(az.actions) || az.actions[i] != a {
			t.Fatalf("actions %v, want %v: recording a final expiry needs the HIGH-risk terminate action", az.actions, want)
		}
	}
	f.called = nil
	deny := permitRig(f, &recordingAuthz{err: authz.ErrAuthorizationDenied})
	if w := do(t, deny, http.MethodPost, "/v1/permits/prm-1/expiry", "p1", `{"evidence_ref":"n"}`); w.Code != http.StatusForbidden || len(f.called) != 0 {
		t.Errorf("denied expiry: %d called=%v", w.Code, f.called)
	}
}
