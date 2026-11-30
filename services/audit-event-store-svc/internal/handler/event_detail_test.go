package handler_test

// Tests for the console's per-event read paths: GET /v1/events/{event_id}
// (one event plus the result of each integrity check) and GET /v1/events/summary
// (tenant-scoped aggregates over a stored_at window).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/audit-event-store-svc/internal/domain"
	"zoiko.io/audit-event-store-svc/internal/store"
)

func get(t *testing.T, r http.Handler, tenant, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req = withPrincipal(req)
	if tenant != "" {
		req = withTenant(req, tenant)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func decodeDetail(t *testing.T, w *httptest.ResponseRecorder) domain.EventDetail {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var d domain.EventDetail
	require.NoError(t, json.NewDecoder(w.Body).Decode(&d))
	return d
}

func decodeSummary(t *testing.T, w *httptest.ResponseRecorder) domain.EventsSummary {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var s domain.EventsSummary
	require.NoError(t, json.NewDecoder(w.Body).Decode(&s))
	return s
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e map[string]string
	require.NoError(t, json.NewDecoder(w.Body).Decode(&e))
	return e["code"]
}

// ── GET /v1/events/{event_id} ────────────────────────────────────────────────

func TestGetEvent_ReturnsTheEventWithItsIntegrityResult(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedTestEvent(t, s, "evt-1", "authorization.denied", "tenant-1", "entity-1", "user-1", "corr-1", `{"action_type":"X"}`)
	seedTestEvent(t, s, "evt-2", "authorization.denied", "tenant-1", "entity-1", "user-2", "corr-2", `{"action_type":"Y"}`)

	d := decodeDetail(t, get(t, r, "tenant-1", "/v1/events/evt-2"))
	assert.Equal(t, "evt-2", d.EventID)
	assert.Equal(t, "authorization.denied", d.EventType)
	assert.Equal(t, "user-2", d.PrincipalID)
	assert.Equal(t, int64(2), d.SequenceNumber)

	assert.Equal(t, domain.IntegrityVerified, d.Integrity.Status)
	require.NotNil(t, d.Integrity.PayloadHashMatches)
	assert.True(t, *d.Integrity.PayloadHashMatches)
	assert.True(t, d.Integrity.PreviousLinkMatches)
	require.NotNil(t, d.Integrity.PredecessorSequence)
	assert.Equal(t, int64(1), *d.Integrity.PredecessorSequence)
	assert.False(t, d.Integrity.CheckedAt.IsZero(), "the check is stamped, so a reader knows how fresh it is")
}

func TestGetEvent_TheGenesisEventHasNoPredecessor(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedTestEvent(t, s, "evt-1", "entity.created", "tenant-1", "entity-1", "user-1", "c", `{}`)

	d := decodeDetail(t, get(t, r, "tenant-1", "/v1/events/evt-1"))
	assert.Equal(t, domain.IntegrityVerified, d.Integrity.Status)
	assert.True(t, d.Integrity.PreviousLinkMatches)
	assert.Nil(t, d.Integrity.PredecessorSequence, "genesis row: nothing precedes it")
}

func TestGetEvent_AnotherTenantsEventIsNotFound_NotForbidden(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedTestEvent(t, s, "evt-theirs", "entity.created", "tenant-2", "entity-9", "user-9", "c", `{}`)

	w := get(t, r, "tenant-1", "/v1/events/evt-theirs")
	require.Equal(t, http.StatusNotFound, w.Code, "must not confirm that another tenant's event exists")
	assert.Equal(t, "event_not_found", errCode(t, w))

	w = get(t, r, "tenant-1", "/v1/events/no-such-event")
	require.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "event_not_found", errCode(t, w), "an absent event and another tenant's event look the same")
}

func TestGetEvent_DetectsAlteredPayloadAndBrokenLink(t *testing.T) {
	t.Run("payload altered after storage", func(t *testing.T) {
		s := store.NewFakeStore()
		r := setupTestRouter(t, s)
		seedTestEvent(t, s, "evt-1", "a.b", "tenant-1", "e", "u", "c", `{"amount":10}`)
		seedTestEvent(t, s, "evt-2", "a.b", "tenant-1", "e", "u", "c", `{"amount":20}`)
		s.TamperPayloadForTest("evt-2", json.RawMessage(`{"amount":9999}`))

		d := decodeDetail(t, get(t, r, "tenant-1", "/v1/events/evt-2"))
		assert.Equal(t, domain.IntegrityFailed, d.Integrity.Status)
		require.NotNil(t, d.Integrity.PayloadHashMatches)
		assert.False(t, *d.Integrity.PayloadHashMatches, "the payload no longer hashes to its payload_hash")
		assert.True(t, d.Integrity.PreviousLinkMatches, "the link is intact; only the payload was changed")
	})

	t.Run("link to the predecessor broken", func(t *testing.T) {
		s := store.NewFakeStore()
		r := setupTestRouter(t, s)
		seedTestEvent(t, s, "evt-1", "a.b", "tenant-1", "e", "u", "c", `{"n":1}`)
		seedTestEvent(t, s, "evt-2", "a.b", "tenant-1", "e", "u", "c", `{"n":2}`)
		s.TamperPreviousHashForTest("evt-2", "deadbeef")

		d := decodeDetail(t, get(t, r, "tenant-1", "/v1/events/evt-2"))
		assert.Equal(t, domain.IntegrityFailed, d.Integrity.Status)
		assert.False(t, d.Integrity.PreviousLinkMatches)
		require.NotNil(t, d.Integrity.PayloadHashMatches)
		assert.True(t, *d.Integrity.PayloadHashMatches)
	})
}

func TestGetEvent_SummaryIsNotShadowedByTheEventIDParameter(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedTestEvent(t, s, "evt-1", "a.b", "tenant-1", "e", "u", "c", `{}`)

	w := get(t, r, "tenant-1", "/v1/events/summary")
	require.Equal(t, http.StatusOK, w.Code, "/v1/events/summary is the summary, not an event whose id is 'summary': %s", w.Body.String())
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	assert.Contains(t, raw, "by_day")
}

func TestGetEvent_RequiresPrincipalAndTenant(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedTestEvent(t, s, "evt-1", "a.b", "tenant-1", "e", "u", "c", `{}`)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, withTenant(httptest.NewRequest(http.MethodGet, "/v1/events/evt-1", nil), "tenant-1"))
	assert.Equal(t, http.StatusUnauthorized, w.Code, "no X-Principal-Id")

	w = get(t, r, "", "/v1/events/evt-1")
	assert.Equal(t, http.StatusUnauthorized, w.Code, "no X-Tenant-Id")
	assert.Equal(t, "tenant_required", errCode(t, w))
}

// ── GET /v1/events/summary ───────────────────────────────────────────────────

// seedAt stores an event and sets its stored_at.
func seedAt(t *testing.T, s *store.FakeStore, at, id, eventType, tenant, entity string) {
	t.Helper()
	seedTestEvent(t, s, id, eventType, tenant, entity, "user", "corr-"+id, `{"k":"`+id+`"}`)
	ts, err := time.Parse(time.RFC3339, at)
	require.NoError(t, err)
	s.SetStoredAtForTest(id, ts)
}

func TestSummary_CountsPerDayAreContinuousAndTenantScoped(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedAt(t, s, "2026-11-10T08:00:00Z", "a1", "authorization.denied", "tenant-1", "entity-1")
	seedAt(t, s, "2026-11-10T17:30:00Z", "a2", "authorization.denied", "tenant-1", "entity-1")
	seedAt(t, s, "2026-11-12T01:00:00Z", "a3", "policy.version.activated", "tenant-1", "entity-2")
	seedAt(t, s, "2026-11-10T09:00:00Z", "b1", "authorization.denied", "tenant-2", "entity-9") // another tenant

	sum := decodeSummary(t, get(t, r, "tenant-1", "/v1/events/summary?from=2026-11-09T00:00:00Z&to=2026-11-13T00:00:00Z"))

	assert.Equal(t, int64(3), sum.Total, "tenant-2's event must not be counted")
	require.Len(t, sum.ByDay, 5, "one entry per UTC day from the 9th to the 13th, inclusive")
	got := map[string]int64{}
	for _, d := range sum.ByDay {
		got[d.Date] = d.Count
	}
	assert.Equal(t, map[string]int64{
		"2026-11-09": 0, "2026-11-10": 2, "2026-11-11": 0, "2026-11-12": 1, "2026-11-13": 0,
	}, got, "days with no events are present with a zero count")
	assert.Equal(t, "2026-11-09", sum.ByDay[0].Date, "oldest first")

	require.Len(t, sum.ByEventType, 2)
	assert.Equal(t, domain.EventTypeCount{EventType: "authorization.denied", Count: 2}, sum.ByEventType[0], "busiest first")
	assert.Equal(t, int64(3), sum.BySourceService[0].Count)
	require.NotNil(t, sum.FirstStoredAt)
	require.NotNil(t, sum.LastStoredAt)
	assert.Equal(t, "2026-11-10T08:00:00Z", sum.FirstStoredAt.UTC().Format(time.RFC3339))
	assert.Equal(t, "2026-11-12T01:00:00Z", sum.LastStoredAt.UTC().Format(time.RFC3339))
}

func TestSummary_WindowAndEntityFilters(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedAt(t, s, "2026-11-01T00:00:00Z", "old", "x.y", "tenant-1", "entity-1")
	seedAt(t, s, "2026-11-10T00:00:00Z", "in1", "x.y", "tenant-1", "entity-1")
	seedAt(t, s, "2026-11-11T00:00:00Z", "in2", "x.y", "tenant-1", "entity-2")

	sum := decodeSummary(t, get(t, r, "tenant-1", "/v1/events/summary?from=2026-11-05T00:00:00Z&to=2026-11-20T00:00:00Z"))
	assert.Equal(t, int64(2), sum.Total, "the event before the window is excluded")

	sum = decodeSummary(t, get(t, r, "tenant-1", "/v1/events/summary?from=2026-11-05T00:00:00Z&to=2026-11-20T00:00:00Z&entity=entity-2"))
	assert.Equal(t, int64(1), sum.Total, "entity filter applies")
	assert.Equal(t, "entity-2", sum.LegalEntityID)
}

func TestSummary_EmptyWindowIsAnEmptySummary_NotAnError(t *testing.T) {
	r := setupTestRouter(t, store.NewFakeStore())
	sum := decodeSummary(t, get(t, r, "tenant-1", "/v1/events/summary?from=2026-11-01T00:00:00Z&to=2026-11-03T00:00:00Z"))
	assert.Equal(t, int64(0), sum.Total)
	assert.Nil(t, sum.FirstStoredAt)
	assert.Len(t, sum.ByDay, 3, "the day series is still returned, zero-filled")
	assert.Empty(t, sum.ByEventType)
	assert.Equal(t, int64(0), sum.Integrity.Checked)
}

func TestSummary_IntegrityCountsReflectTampering(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedAt(t, s, "2026-11-10T00:00:00Z", "e1", "a.b", "tenant-1", "e")
	seedAt(t, s, "2026-11-10T00:01:00Z", "e2", "a.b", "tenant-1", "e")
	seedAt(t, s, "2026-11-10T00:02:00Z", "e3", "a.b", "tenant-1", "e")
	q := "/v1/events/summary?from=2026-11-09T00:00:00Z&to=2026-11-11T00:00:00Z"

	sum := decodeSummary(t, get(t, r, "tenant-1", q))
	assert.Equal(t, domain.IntegritySummary{Checked: 3, Verified: 3}, sum.Integrity)

	s.TamperPayloadForTest("e2", json.RawMessage(`{"altered":true}`))
	sum = decodeSummary(t, get(t, r, "tenant-1", q))
	assert.Equal(t, int64(3), sum.Integrity.Checked)
	assert.Equal(t, int64(2), sum.Integrity.Verified)
	assert.Equal(t, int64(1), sum.Integrity.Failed, "the altered event is counted as failed, not hidden")
	assert.False(t, sum.Integrity.Truncated)
}

func TestSummary_DefaultWindowIsTheLast14Days(t *testing.T) {
	r := setupTestRouter(t, store.NewFakeStore())
	before := time.Now().UTC()
	sum := decodeSummary(t, get(t, r, "tenant-1", "/v1/events/summary"))
	after := time.Now().UTC()

	assert.False(t, sum.To.Before(before.Add(-time.Second)) || sum.To.After(after.Add(time.Second)), "to is now")
	assert.Equal(t, 14*24*time.Hour, sum.To.Sub(sum.From))
	assert.GreaterOrEqual(t, len(sum.ByDay), 14)
}

func TestSummary_MalformedWindowIsRejected_NotReplacedWithADefault(t *testing.T) {
	r := setupTestRouter(t, store.NewFakeStore())
	for _, tc := range []struct{ name, query, code string }{
		{"malformed from", "?from=yesterday", "invalid_from"},
		{"malformed to", "?to=2026-13-45T00:00:00Z", "invalid_to"},
		{"from after to", "?from=2026-02-01T00:00:00Z&to=2026-01-01T00:00:00Z", "invalid_range"},
		{"window over 366 days", "?from=2024-01-01T00:00:00Z&to=2026-01-01T00:00:00Z", "window_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := get(t, r, "tenant-1", "/v1/events/summary"+tc.query)
			require.Equal(t, http.StatusBadRequest, w.Code)
			assert.Equal(t, tc.code, errCode(t, w))
		})
	}
}

func TestSummary_RequiresPrincipalAndTenant(t *testing.T) {
	r := setupTestRouter(t, store.NewFakeStore())

	w := httptest.NewRecorder()
	r.ServeHTTP(w, withTenant(httptest.NewRequest(http.MethodGet, "/v1/events/summary", nil), "tenant-1"))
	assert.Equal(t, http.StatusUnauthorized, w.Code, "no X-Principal-Id")

	w = get(t, r, "", "/v1/events/summary")
	assert.Equal(t, http.StatusUnauthorized, w.Code, "no X-Tenant-Id")
}

// ── GET /v1/events carries each event's own integrity status ─────────────────

func TestListEvents_EachEventCarriesItsOwnIntegrityStatus(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	seedTestEvent(t, s, "evt-1", "a.b", "tenant-1", "e", "u", "c", `{"n":1}`)
	seedTestEvent(t, s, "evt-2", "a.b", "tenant-1", "e", "u", "c", `{"n":2}`)
	seedTestEvent(t, s, "evt-3", "a.b", "tenant-1", "e", "u", "c", `{"n":3}`)

	res := decodeResult(t, getEvents(t, r, "tenant-1", ""))
	assert.True(t, res.HashChainValid)
	for _, ev := range res.Events {
		assert.Equal(t, domain.IntegrityVerified, ev.IntegrityStatus, ev.EventID)
	}

	s.TamperPayloadForTest("evt-2", json.RawMessage(`{"n":999}`))
	res = decodeResult(t, getEvents(t, r, "tenant-1", ""))
	assert.False(t, res.HashChainValid, "the page-level verdict still goes false when any event on the page fails")
	byID := map[string]domain.EventIntegrityStatus{}
	for _, ev := range res.Events {
		byID[ev.EventID] = ev.IntegrityStatus
	}
	assert.Equal(t, domain.IntegrityFailed, byID["evt-2"], "the altered event is identified")
	assert.Equal(t, domain.IntegrityVerified, byID["evt-1"], "its neighbours are not blamed")
	assert.Equal(t, domain.IntegrityVerified, byID["evt-3"])
}
