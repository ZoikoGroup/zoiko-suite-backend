package handler

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/jurisdictions"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// fakeChecker answers a code check from a fixed table and records who it was asked as.
type fakeChecker struct {
	answers   map[string]string
	asked     []string
	tenant    string
	principal string
}

func (f *fakeChecker) Check(_ context.Context, tenant, principal, code string) string {
	f.asked = append(f.asked, code)
	f.tenant, f.principal = tenant, principal
	if a, ok := f.answers[code]; ok {
		return a
	}
	return jurisdictions.NotChecked
}

type fakeLeadStore struct {
	store.PermitLeadStore
	got domain.SetLeadProfileRequest
}

func (f *fakeLeadStore) SetPermitLeadProfile(_ context.Context, r domain.SetLeadProfileRequest, actor string) (*domain.LeadProfile, error) {
	f.got = r
	return &domain.LeadProfile{LegalEntityID: r.LegalEntityID, JurisdictionID: r.JurisdictionID, JurisdictionCheck: r.JurisdictionCheck, SetBy: actor, Version: 1}, nil
}

func leadRig(f *fakeLeadStore, c jurisdictions.Checker) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterLeadRoutes(r, NewLeadHandler(New(newMockStore(), &recordingAuthz{}, zap.NewNop()).WithJurisdictions(c), f))
	return r
}

func TestLead_RecordsWhatTheRulesServiceSaid(t *testing.T) {
	chk := &fakeChecker{answers: map[string]string{"GB": jurisdictions.Verified, "ZZ": jurisdictions.Unknown, "OLD": jurisdictions.Retired}}
	for code, want := range map[string]string{"GB": "VERIFIED", "ZZ": "UNKNOWN_TO_RULES_SERVICE", "OLD": "RETIRED", "FR": "NOT_CHECKED"} {
		f := &fakeLeadStore{}
		w := do(t, leadRig(f, chk), http.MethodPost, "/v1/permit-lead-profiles", "p1",
			`{"legal_entity_id":"le-1","jurisdiction_id":"`+code+`","renewal_lead_days":60,"reason":"policy"}`)
		if w.Code != http.StatusCreated || f.got.JurisdictionCheck != want {
			t.Errorf("%s: status %d, stored check %q, want %s", code, w.Code, f.got.JurisdictionCheck, want)
		}
	}
	if chk.tenant != "t1" || chk.principal != "p1" {
		t.Errorf("the check was made as %q/%q, not the caller", chk.tenant, chk.principal)
	}
}

func TestLead_WildcardIsNotSentAndNoCheckerLeavesNotChecked(t *testing.T) {
	chk := &fakeChecker{}
	f := &fakeLeadStore{}
	w := do(t, leadRig(f, chk), http.MethodPost, "/v1/permit-lead-profiles", "p1", `{"legal_entity_id":"le-1","jurisdiction_id":"*","renewal_lead_days":60,"reason":"policy"}`)
	if w.Code != http.StatusCreated || f.got.JurisdictionCheck != "NOT_APPLICABLE" || len(chk.asked) != 0 {
		t.Errorf("wildcard: %d %q, asked %v", w.Code, f.got.JurisdictionCheck, chk.asked)
	}
	f = &fakeLeadStore{}
	w = do(t, leadRig(f, nil), http.MethodPost, "/v1/permit-lead-profiles", "p1", `{"legal_entity_id":"le-1","jurisdiction_id":"GB","renewal_lead_days":60,"reason":"policy"}`)
	if w.Code != http.StatusCreated || f.got.JurisdictionCheck != "NOT_CHECKED" {
		t.Errorf("unconfigured: %d %q", w.Code, f.got.JurisdictionCheck)
	}
}

func TestPermit_CreateRecordsTheJurisdictionCheck(t *testing.T) {
	f := &fakePermitStore{}
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterPermitRoutes(r, NewPermitHandler(New(newMockStore(), &recordingAuthz{}, zap.NewNop()).WithJurisdictions(&fakeChecker{answers: map[string]string{"GB": jurisdictions.Verified}}), f))
	body := func(j string) string {
		return `{"legal_entity_id":"le-1","permit_type":"OPERATING_PERMIT","title":"Site","authority":"City Council","jurisdiction_id":"` + j + `"}`
	}
	if w := do(t, r, http.MethodPost, "/v1/permits", "p1", body("GB")); w.Code != http.StatusCreated || f.created.JurisdictionCheck != "VERIFIED" {
		t.Fatalf("known code: %d %+v", w.Code, f.created)
	}
	// A code the service cannot place is recorded as not checked, and the permit is still taken.
	if w := do(t, r, http.MethodPost, "/v1/permits", "p1", body("XX")); w.Code != http.StatusCreated || f.created.JurisdictionCheck != "NOT_CHECKED" {
		t.Fatalf("unplaced code: %d %+v", w.Code, f.created)
	}
}
