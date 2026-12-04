package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/store"
)

type covStore struct {
	rows []store.CoverageRow
	asOf string
}

func (s *covStore) ListCoverage(_ context.Context, asOf string) ([]store.CoverageRow, error) {
	s.asOf = asOf
	return s.rows, nil
}

func covGet(t *testing.T, st *covStore, az rdAuthz, principal, entity string) (int, Coverage) {
	t.Helper()
	h := NewCoverage(st, az, zap.NewNop())
	h.now = func() time.Time { return time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC) }
	r := chi.NewRouter()
	RegisterCoverageRoutes(r, h)
	req := httptest.NewRequest(http.MethodGet, "/v1/payroll/coverage", nil)
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	if entity != "" {
		req.Header.Set("X-Legal-Entity-Id", entity)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	var out Coverage
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestCoverage_Guards(t *testing.T) {
	if c, _ := covGet(t, &covStore{}, rdAuthz{}, "", "le1"); c != 401 {
		t.Errorf("no principal: %d", c)
	}
	if c, _ := covGet(t, &covStore{}, rdAuthz{}, "p", ""); c != 400 {
		t.Errorf("no entity: %d", c)
	}
	az := rdAuthz{deny: map[string]bool{actionRunView: true}}
	if c, _ := covGet(t, &covStore{}, az, "p", "le1"); c != 403 {
		t.Errorf("denied: %d", c)
	}
}

func TestCoverage_VerdictPerJurisdiction(t *testing.T) {
	st := &covStore{rows: []store.CoverageRow{
		{JurisdictionID: "GB", ManifestCount: 2, EffectiveManifests: 1},
		{JurisdictionID: "FR", ManifestCount: 1, EffectiveManifests: 0},
		{JurisdictionID: "IN", RunCount: 3},
	}}
	code, out := covGet(t, st, rdAuthz{}, "p", "le1")
	if code != 200 || st.asOf != "2026-12-04" || out.AsOf != "2026-12-04" {
		t.Fatalf("code=%d asOf=%q", code, st.asOf)
	}
	want := map[string]bool{"FR": false, "GB": true, "IN": false}
	if len(out.Entries) != 3 {
		t.Fatalf("entries: %+v", out.Entries)
	}
	for _, e := range out.Entries {
		if e.Covered != want[e.JurisdictionID] || e.Status == "" {
			t.Errorf("%s: %+v", e.JurisdictionID, e)
		}
	}
	if out.Entries[0].JurisdictionID != "FR" {
		t.Error("entries must be sorted by jurisdiction")
	}
}
