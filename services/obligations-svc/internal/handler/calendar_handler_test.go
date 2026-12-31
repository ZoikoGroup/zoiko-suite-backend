package handler_test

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

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/handler"
	svcmiddleware "zoiko.io/obligations-svc/internal/middleware"
)

type calendarClocks struct {
	*stubClocks
	got  domain.CalendarFilter
	now  time.Time
	list []*domain.Clock
}

func (c *calendarClocks) ListCalendar(_ context.Context, f domain.CalendarFilter, now time.Time) ([]*domain.Clock, error) {
	c.got, c.now = f, now
	return c.list, nil
}

func calendarRig(t *testing.T, store handler.ClockStore) (*consoleRig, chi.Router) {
	t.Helper()
	rig := newConsoleRig(t)
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(rig.store, &stubValidator{}, rig.authz, zap.NewNop()).WithClocks(store, &stubCalc{}, &stubWorkflow{})
	handler.RegisterRoutes(r, h)
	return rig, r
}

func getCal(r chi.Router, path string) *httptest.ResponseRecorder {
	req := withIdentity(httptest.NewRequest(http.MethodGet, path, bytes.NewBufferString("")))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestLEG12_Calendar_ValidatesAuthorisesAndPassesTheWindow(t *testing.T) {
	const le = "22222222-2222-2222-2222-222222222222"
	cc := &calendarClocks{stubClocks: &stubClocks{}, list: []*domain.Clock{{ClockID: "c-1", LegalEntityID: le,
		ClockClass: domain.ClockClassHardLegal, StoredState: domain.ClockStateActive, DueAt: time.Now().Add(24 * time.Hour)}}}
	rig, r := calendarRig(t, cc)

	for name, path := range map[string]string{
		"no entity":   "/v1/obligation-calendar",
		"bad entity":  "/v1/obligation-calendar?legal_entity_id=x",
		"bad view":    "/v1/obligation-calendar?legal_entity_id=" + le + "&view=soon",
		"bad class":   "/v1/obligation-calendar?legal_entity_id=" + le + "&clock_class=NOPE",
		"bad from":    "/v1/obligation-calendar?legal_entity_id=" + le + "&from=yesterday",
		"bad to":      "/v1/obligation-calendar?legal_entity_id=" + le + "&to=tomorrow",
		"to<=from":    "/v1/obligation-calendar?legal_entity_id=" + le + "&from=2026-06-01&to=2026-05-01",
		"bad cursor":  "/v1/obligation-calendar?legal_entity_id=" + le + "&cursor=zzz",
		"offset used": "/v1/obligation-calendar?legal_entity_id=" + le + "&offset=5",
	} {
		if w := getCal(r, path); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, w.Code)
		}
	}

	w := getCal(r, "/v1/obligation-calendar?legal_entity_id="+le+"&view=overdue&clock_class=HARD_LEGAL&from=2026-06-01&to=2026-06-30")
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if cc.got.View != "overdue" || cc.got.ClockClass != domain.ClockClassHardLegal || cc.got.LegalEntityID != le {
		t.Fatalf("filter %+v", cc.got)
	}
	// A date-only "to" covers the whole day; "from" starts at midnight UTC.
	if !cc.got.DueFrom.Equal(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)) || !cc.got.DueBefore.Equal(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("window %v .. %v", cc.got.DueFrom, cc.got.DueBefore)
	}
	// An instant "to" is exclusive and used as given.
	getCal(r, "/v1/obligation-calendar?legal_entity_id="+le+"&to=2026-06-30T12:00:00Z")
	if !cc.got.DueBefore.Equal(time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("instant window %v", cc.got.DueBefore)
	}
	var clocks []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &clocks); err != nil || len(clocks) != 1 || clocks[0]["clock_state"] == nil {
		t.Fatalf("body %s (%v)", w.Body, err)
	}

	rig.authz.deny["OBLIGATION_READ"] = true
	if w := getCal(r, "/v1/obligation-calendar?legal_entity_id="+le); w.Code != http.StatusForbidden {
		t.Fatalf("denied: %d", w.Code)
	}
}

// A clock store that cannot serve the calendar answers 503 rather than a wrong list.
func TestLEG12_Calendar_UnsupportedStoreIs503(t *testing.T) {
	_, r := calendarRig(t, &stubClocks{})
	if w := getCal(r, "/v1/obligation-calendar?legal_entity_id=22222222-2222-2222-2222-222222222222"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", w.Code)
	}
}
