package handler

import (
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"context"
	"net/http"
	"testing"
	"zoiko.io/filing-tracker-svc/internal/middleware"

	"zoiko.io/filing-tracker-svc/internal/authz"
	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/store"
)

type fakeWaiverStore struct {
	*fakePermitStore
	waived   []string
	schedule []domain.RenewalScheduleItem
	days     int
}

func (f *fakeWaiverStore) WaivePermitCondition(_ context.Context, _, cid string, _ domain.WaiveConditionRequest, _ string, _ store.EventMeta) (*domain.PermitCondition, error) {
	if cid == "met" {
		return nil, domain.ErrPermitConditionMet
	}
	if cid == "waived" {
		return nil, domain.ErrPermitConditionWaived
	}
	f.waived = append(f.waived, cid)
	return &domain.PermitCondition{ConditionID: cid, Status: "WAIVED"}, nil
}
func (f *fakeWaiverStore) ListRenewalSchedule(_ context.Context, _, _ string, days int) ([]domain.RenewalScheduleItem, error) {
	f.days = days
	return f.schedule, nil
}

func TestPermit_WaiveConditionRoute(t *testing.T) {
	f := &fakeWaiverStore{fakePermitStore: &fakePermitStore{permit: livePermit()}}
	az := &recordingAuthz{}
	h := permitRigWith(f, az)
	p := "/v1/permits/prm-1/conditions/c1/waive"
	if w := do(t, h, http.MethodPost, p, "p1", `{"reason":"authority removed it","evidence_ref":"letter-1"}`); w.Code != http.StatusOK || len(f.waived) != 1 {
		t.Fatalf("waive: %d %s", w.Code, w.Body.String())
	}
	if len(az.actions) != 1 || az.actions[0] != ActionPermitStatusChange {
		t.Errorf("actions %v", az.actions)
	}
	if w := do(t, h, http.MethodPost, p, "p1", `{"reason":"x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("waiver with no authority evidence: %d, want 400", w.Code)
	}
	if w := do(t, h, http.MethodPost, p, "p1", `{"evidence_ref":"x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("waiver with no reason: %d, want 400", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/conditions/met/waive", "p1", `{"reason":"r","evidence_ref":"e"}`); w.Code != http.StatusConflict {
		t.Errorf("waiving a met condition: %d, want 409", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/conditions/waived/waive", "p1", `{"reason":"r","evidence_ref":"e"}`); w.Code != http.StatusConflict {
		t.Errorf("waiving twice: %d, want 409", w.Code)
	}
	n := len(f.waived)
	deny := permitRigWith(f, &recordingAuthz{err: authz.ErrAuthorizationDenied})
	if w := do(t, deny, http.MethodPost, p, "p1", `{"reason":"r","evidence_ref":"e"}`); w.Code != http.StatusForbidden || len(f.waived) != n {
		t.Errorf("denied waiver: %d", w.Code)
	}
	if w := do(t, h, http.MethodPost, p, "", `{"reason":"r","evidence_ref":"e"}`); w.Code != http.StatusUnauthorized {
		t.Errorf("no principal: %d", w.Code)
	}
	// a store without the waiver capability answers 501 rather than panicking
	if w := do(t, permitRig(&fakePermitStore{permit: livePermit()}, az), http.MethodPost, p, "p1", `{"reason":"r","evidence_ref":"e"}`); w.Code != http.StatusNotImplemented {
		t.Errorf("no waiver store: %d, want 501", w.Code)
	}
}

func TestPermit_RenewalScheduleRoute(t *testing.T) {
	f := &fakeWaiverStore{fakePermitStore: &fakePermitStore{permit: livePermit()}, schedule: []domain.RenewalScheduleItem{{PermitID: "prm-1", LeadSource: "DEFAULT", DateBasis: "DATE_ONLY"}}}
	az := &recordingAuthz{}
	h := permitRigWith(f, az)
	w := do(t, h, http.MethodGet, "/v1/permit-renewal-schedule?legal_entity_id=le-1&within_days=30", "p1", "")
	if w.Code != http.StatusOK || f.days != 30 || az.actions[0] != ActionPermitRead || az.scopes[0] != "le-1" {
		t.Fatalf("schedule: %d %s days=%d %v", w.Code, w.Body.String(), f.days, az.actions)
	}
	if w := do(t, h, http.MethodGet, "/v1/permit-renewal-schedule", "p1", ""); w.Code != http.StatusBadRequest {
		t.Errorf("no entity: %d", w.Code)
	}
	if w := do(t, h, http.MethodGet, "/v1/permit-renewal-schedule?legal_entity_id=le-1&within_days=0", "p1", ""); w.Code != http.StatusBadRequest {
		t.Errorf("within_days=0: %d", w.Code)
	}
}

func permitRigWith(f store.PermitStore, az AuthzClient) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	p := NewPermitHandler(New(newMockStore(), az, zap.NewNop()).WithContainmentGuard(allowGuard{}), f)
	p.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterPermitRoutes(r, p)
	return r
}
