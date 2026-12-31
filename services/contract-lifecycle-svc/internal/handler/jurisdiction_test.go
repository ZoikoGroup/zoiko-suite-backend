package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/jurisdictions"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/store"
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

type capturingModelStore struct {
	store.IPModelStore
	priority  domain.RecordIPPriorityRequest
	territory domain.AddIPTerritoryRequest
}

func (c *capturingModelStore) RecordIPPriority(_ context.Context, _ string, r domain.RecordIPPriorityRequest, _ string, _ store.Audit) (*domain.IPAsset, error) {
	c.priority = r
	return &domain.IPAsset{AssetID: "ipa-1", PriorityCountryCheck: r.CountryCheck}, nil
}
func (c *capturingModelStore) AddIPTerritory(_ context.Context, _ string, r domain.AddIPTerritoryRequest, _ string, _ store.Audit) (*domain.IPTerritory, error) {
	c.territory = r
	return &domain.IPTerritory{TerritoryID: "ipt-1", Territory: r.Territory, CodeCheck: r.CodeCheck}, nil
}

type capturingLeadStore struct {
	store.IPLeadStore
	got domain.SetIPLeadProfileRequest
}

func (c *capturingLeadStore) SetIPLeadProfile(_ context.Context, r domain.SetIPLeadProfileRequest, actor string) (*domain.IPLeadProfile, error) {
	c.got = r
	return &domain.IPLeadProfile{LegalEntityID: r.LegalEntityID, JurisdictionID: r.JurisdictionID, JurisdictionCheck: r.JurisdictionCheck, SetBy: actor, Version: 1}, nil
}

func jurRig(ms *capturingModelStore, ls *capturingLeadStore, c jurisdictions.Checker) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	h := New(newStubStore(), &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).WithJurisdictions(c)
	ip := NewIPHandler(h, &fakeIPStore{asset: &domain.IPAsset{AssetID: "ipa-1", LegalEntityID: "le-1", IPType: "TRADEMARK", Status: domain.IPRegistered}})
	ip.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterIPRoutes(r, ip)
	RegisterIPModelRoutes(r, NewIPModelHandler(ip, ms))
	RegisterIPLeadRoutes(r, NewIPLeadHandler(h, ls))
	return r
}

func TestJurisdiction_LeadProfileRecordsTheAnswer(t *testing.T) {
	chk := &fakeChecker{answers: map[string]string{"GB": jurisdictions.Verified, "ZZ": jurisdictions.Unknown}}
	for code, want := range map[string]string{"GB": "VERIFIED", "ZZ": "UNKNOWN_TO_RULES_SERVICE", "FR": "NOT_CHECKED", "*": "NOT_APPLICABLE"} {
		ls := &capturingLeadStore{}
		w := call(jurRig(&capturingModelStore{}, ls, chk), "ip-1", http.MethodPost, "/v1/ip-lead-profiles",
			map[string]interface{}{"legal_entity_id": "le-1", "jurisdiction_id": code, "renewal_lead_days": 60, "reason": "policy"})
		if w.Code != http.StatusCreated || ls.got.JurisdictionCheck != want {
			t.Errorf("%s: %d, stored %q, want %s", code, w.Code, ls.got.JurisdictionCheck, want)
		}
	}
	if chk.tenant != "t1" || chk.principal != "ip-1" {
		t.Errorf("checked as %q/%q, not the caller", chk.tenant, chk.principal)
	}
	for _, c := range chk.asked {
		if c == "*" {
			t.Error("the entity-wide wildcard was sent to the rules service")
		}
	}
}

func TestJurisdiction_PriorityCountryAndTerritoryAreChecked(t *testing.T) {
	chk := &fakeChecker{answers: map[string]string{"GB": jurisdictions.Verified, "EU": jurisdictions.Retired}}
	ms := &capturingModelStore{}
	h := jurRig(ms, &capturingLeadStore{}, chk)
	if w := call(h, "ip-1", http.MethodPost, "/v1/ip-assets/ipa-1/priority", map[string]string{
		"priority_date": "2025-01-01", "priority_country": "gb", "priority_application_no": "A1", "evidence_ref": "d"}); w.Code != http.StatusOK || ms.priority.CountryCheck != "VERIFIED" {
		t.Fatalf("priority: %d %q", w.Code, ms.priority.CountryCheck)
	}
	// The territory is normalised before it is asked about, and a retired code is recorded as retired, not refused.
	if w := call(h, "ip-1", http.MethodPost, "/v1/ip-assets/ipa-1/territories", map[string]string{"territory": "eu"}); w.Code != http.StatusCreated || ms.territory.CodeCheck != "RETIRED" {
		t.Fatalf("territory: %d %q", w.Code, ms.territory.CodeCheck)
	}
	if chk.asked[0] != "GB" || chk.asked[1] != "EU" {
		t.Errorf("asked %v, want the normalised codes GB and EU", chk.asked)
	}
	// No checker configured: the write goes through and says NOT_CHECKED.
	ms2 := &capturingModelStore{}
	if w := call(jurRig(ms2, &capturingLeadStore{}, nil), "ip-1", http.MethodPost, "/v1/ip-assets/ipa-1/territories", map[string]string{"territory": "GB"}); w.Code != http.StatusCreated || ms2.territory.CodeCheck != "NOT_CHECKED" {
		t.Errorf("unconfigured: %d %q", w.Code, ms2.territory.CodeCheck)
	}
}
