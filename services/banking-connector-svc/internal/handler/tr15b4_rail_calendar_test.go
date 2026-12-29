package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/authz"
	"zoiko.io/banking-connector-svc/internal/clients"
	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

// ── fakes ────────────────────────────────────────────────────────────────────

type railFakeStore struct {
	mu        sync.Mutex
	proposals []domain.ProposeRailCalendarParams
	snaps     []*domain.HolidayCalendarSnapshot
	profiles  map[string]*domain.RailCalendarProfile
	decideErr error
	forErr    error
	covering  []domain.RailCalendarProfile
	anyActive bool
	forArgs   []string
	decisions []string
}

func newRailFakeStore() *railFakeStore {
	return &railFakeStore{profiles: map[string]*domain.RailCalendarProfile{}}
}

func (s *railFakeStore) ProposeRailCalendarProfile(_ context.Context, p domain.ProposeRailCalendarParams, snap *domain.HolidayCalendarSnapshot) (*domain.RailCalendarProfile, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.Normalize()
	if err := p.Validate(); err != nil {
		return nil, false, err
	}
	if err := p.ValidateSnapshot(snap); err != nil {
		return nil, false, err
	}
	for id, pr := range s.profiles {
		if pr.Reason == p.RequestKey {
			return s.profiles[id], false, nil
		}
	}
	s.proposals = append(s.proposals, p)
	s.snaps = append(s.snaps, snap)
	id := fmt.Sprintf("rp-%d", len(s.proposals))
	pr := &domain.RailCalendarProfile{ProfileID: id, TenantID: p.TenantID, BankIdentifier: p.BankIdentifier, CurrencyCode: p.CurrencyCode,
		Availability: p.Availability, HolidayCalendar: snap, Status: domain.RailProfilePending, ProposedBy: p.ProposedBy,
		Reason: p.RequestKey, ContentDigest: domain.RailContentDigest(p, snap)}
	s.profiles[id] = pr
	return pr, true, nil
}

func (s *railFakeStore) GetRailCalendarProfile(_ context.Context, tenantID, id string) (*domain.RailCalendarProfile, error) {
	if pr, ok := s.profiles[id]; ok && pr.TenantID == tenantID {
		return pr, nil
	}
	return nil, domain.ErrRailProfileNotFound
}

func (s *railFakeStore) ListRailCalendarProfiles(_ context.Context, tenantID, bank, ccy, status string) ([]domain.RailCalendarProfile, error) {
	s.forArgs = append(s.forArgs, tenantID+"|"+bank+"|"+ccy+"|"+status)
	return []domain.RailCalendarProfile{}, nil
}

func (s *railFakeStore) decide(kind, tenantID, id, who, text string) (*domain.RailCalendarProfile, error) {
	s.decisions = append(s.decisions, kind+"|"+tenantID+"|"+id+"|"+who+"|"+text)
	if s.decideErr != nil {
		return nil, s.decideErr
	}
	return &domain.RailCalendarProfile{ProfileID: id}, nil
}

func (s *railFakeStore) ApproveRailCalendarProfile(_ context.Context, tenantID, id, who, note string) (*domain.RailCalendarProfile, error) {
	return s.decide("approve", tenantID, id, who, note)
}

func (s *railFakeStore) RejectRailCalendarProfile(_ context.Context, tenantID, id, who, note string) (*domain.RailCalendarProfile, error) {
	return s.decide("reject", tenantID, id, who, note)
}

func (s *railFakeStore) RevokeRailCalendarProfile(_ context.Context, tenantID, id, who, reason string) (*domain.RailCalendarProfile, error) {
	return s.decide("revoke", tenantID, id, who, reason)
}

func (s *railFakeStore) RailCalendarProfilesFor(_ context.Context, tenantID, bank, ccy, date string) ([]domain.RailCalendarProfile, bool, error) {
	s.forArgs = append(s.forArgs, tenantID+"|"+bank+"|"+ccy+"|"+date)
	return s.covering, s.anyActive, s.forErr
}

var _ store.RailCalendarStore = (*railFakeStore)(nil)

type fakeHolidays struct {
	calls []string
	snap  *domain.HolidayCalendarSnapshot
	err   error
}

func (f *fakeHolidays) CalendarVersion(_ context.Context, tenantID, principalID, _ string, code string, version int) (*domain.HolidayCalendarSnapshot, error) {
	f.calls = append(f.calls, fmt.Sprintf("%s|%s|%s|%d", tenantID, principalID, code, version))
	return f.snap, f.err
}

func railSnapshot() *domain.HolidayCalendarSnapshot {
	return &domain.HolidayCalendarSnapshot{CalendarCode: "GB-EAW", Version: 3, ContentDigest: "sha256:ref10", EffectiveFrom: "2027-01-01",
		Timezone: "Europe/London", WeekendDays: []int{0, 6}, Holidays: []domain.SnapshotHoliday{{Date: "2027-12-27", Name: "Christmas (observed)"}}}
}

// railAuthz grants (principal|action) pairs and records the scope every check named. Like authorization-svc, it cannot
// decide a platform-scope approval for a caller that names no tenant.
type railAuthz struct {
	mu     sync.Mutex
	grants map[string]bool
	scopes []string
}

func (a *railAuthz) server(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			PrincipalID   string `json:"principal_id"`
			LegalEntityID string `json:"legal_entity_id"`
			ActionType    string `json:"action_type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ActionType == BANKING_RAIL_CALENDAR_APPROVE && r.Header.Get("X-Tenant-Id") != "tenant-rail" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		a.mu.Lock()
		a.scopes = append(a.scopes, req.LegalEntityID+"|"+req.ActionType)
		ok := a.grants[req.PrincipalID+"|"+req.ActionType]
		a.mu.Unlock()
		outcome := "DENIED"
		if ok {
			outcome = "GRANTED"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"decision_outcome": outcome})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

type railRig struct {
	r     http.Handler
	st    *railFakeStore
	hol   *fakeHolidays
	authz *railAuthz
}

func newRailRig(t *testing.T, withHolidays bool) *railRig {
	st, hol := newRailFakeStore(), &fakeHolidays{snap: railSnapshot()}
	az := &railAuthz{grants: map[string]bool{
		"ops-1|" + BANKING_RAIL_CALENDAR_MANAGE: true, "ops-1|" + BANKING_RAIL_CALENDAR_READ: true,
		"checker-1|" + BANKING_RAIL_CALENDAR_APPROVE: true, "checker-1|" + BANKING_RAIL_CALENDAR_READ: true,
	}}
	h := New(store.NewMemoryStore(), authz.NewClient(az.server(t)), zap.NewNop())
	if withHolidays {
		h = h.WithHolidayCalendars(hol)
	}
	r := chi.NewRouter()
	r.Use(middleware.TenantContext)
	rh := &RailCalendarHandler{Handler: h, rails: st, now: func() time.Time { return time.Date(2027, 1, 6, 9, 0, 0, 0, time.UTC) }}
	r.Get("/v1/banking/rail-calendars", rh.List)
	r.Post("/v1/banking/rail-calendars", rh.Propose)
	r.Get("/v1/banking/rail-calendars/eligibility", rh.Eligibility)
	r.Get("/v1/banking/rail-calendars/{id}", rh.Get)
	r.Post("/v1/banking/rail-calendars/{id}/approve", rh.Approve)
	r.Post("/v1/banking/rail-calendars/{id}/reject", rh.Reject)
	r.Post("/v1/banking/rail-calendars/{id}/revoke", rh.Revoke)
	return &railRig{r: r, st: st, hol: hol, authz: az}
}

func (g *railRig) do(method, path, principal, key string, body any, hdr ...string) *httptest.ResponseRecorder {
	var raw []byte
	switch b := body.(type) {
	case nil:
	case string:
		raw = []byte(b)
	default:
		raw, _ = json.Marshal(b)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", "tenant-rail")
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	g.r.ServeHTTP(w, req)
	return w
}

func railCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || !strings.Contains(w.Body.String(), `"code":"`+code+`"`) {
		t.Fatalf("want %d %s, got %d %s", status, code, w.Code, w.Body.String())
	}
}

func proposalBody() map[string]any {
	return map[string]any{
		"bank_identifier": "BANKGB2L", "currency_code": "GBP", "rail_code": "FPS_BACS", "availability": "BUSINESS_DAYS",
		"timezone": "Europe/London", "cutoff_time": "15:30", "value_date_guaranteed": true, "holiday_calendar_code": "GB-EAW",
		"holiday_calendar_version": 3, "holiday_calendar_digest": "sha256:ref10", "closure_dates": []string{"2027-06-01"},
		"effective_from": "2027-01-01", "effective_to": "2027-12-31", "evidence_ref": "bank notice", "reason": "launch",
	}
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestTR15b4_ProposePinsTheREF10VersionAndIsIdempotent(t *testing.T) {
	g := newRailRig(t, true)
	w := g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k-1", proposalBody())
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if len(g.hol.calls) != 1 || g.hol.calls[0] != "tenant-rail|ops-1|GB-EAW|3" {
		t.Fatalf("REF-10 read: %v", g.hol.calls)
	}
	if len(g.st.snaps) != 1 || g.st.snaps[0] == nil || g.st.snaps[0].ContentDigest != "sha256:ref10" {
		t.Fatalf("the snapshot is stored with the proposal: %+v", g.st.snaps)
	}
	p := g.st.proposals[0]
	if p.ProposedBy != "ops-1" || p.RequestKey != "k-1" || p.TenantID != "tenant-rail" || !p.ValueDateGuaranteed {
		t.Fatalf("%+v", p)
	}
	if w := g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k-1", proposalBody()); w.Code != http.StatusOK {
		t.Fatalf("a retry answers 200: %d", w.Code)
	}
	for _, s := range g.authz.scopes {
		if !strings.HasPrefix(s, "PLATFORM|") {
			t.Errorf("scope %s", s)
		}
	}
}

func TestTR15b4_ProposeRefusals(t *testing.T) {
	g := newRailRig(t, true)
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "", proposalBody()), http.StatusBadRequest, "invalid_rail_calendar")
	nog := proposalBody()
	delete(nog, "value_date_guaranteed")
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k", nog), http.StatusBadRequest, "invalid_rail_calendar")
	extra := proposalBody()
	extra["weekend"] = "sat"
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k", extra), http.StatusBadRequest, "invalid_request_body")
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars", "", "k", proposalBody()), http.StatusUnauthorized, "identity_missing")
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars", "checker-1", "k", proposalBody()), http.StatusForbidden, "authorization_denied")
	bad := proposalBody()
	bad["timezone"] = "Local"
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k", bad), http.StatusBadRequest, "invalid_rail_calendar")
	if len(g.hol.calls) != 0 {
		t.Fatalf("nothing invalid reaches REF-10: %v", g.hol.calls)
	}
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrHolidayCalendarUnavailable, http.StatusServiceUnavailable, "holiday_calendar_unavailable"},
		{clients.ErrHolidayCalendarNotFound, http.StatusUnprocessableEntity, "holiday_calendar_not_found"},
		{fmt.Errorf("%w: DRAFT", domain.ErrHolidayCalendarMismatch), http.StatusUnprocessableEntity, "holiday_calendar_mismatch"},
	} {
		g.hol.err = c.err
		railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k", proposalBody()), c.status, c.code)
	}
	g.hol.err = nil
	g.hol.snap = railSnapshot()
	g.hol.snap.ContentDigest = "sha256:changed-since-review"
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k", proposalBody()), http.StatusUnprocessableEntity, "holiday_calendar_mismatch")
	if len(g.st.proposals) != 0 {
		t.Fatalf("nothing was proposed: %+v", g.st.proposals)
	}
	// without a REF-10 client a business-day rail cannot be proposed
	nh := newRailRig(t, false)
	railCode(t, nh.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k", proposalBody()), http.StatusServiceUnavailable, "holiday_calendar_unavailable")
}

func TestTR15b4_A24x7RailNeedsNoHolidayCalendar(t *testing.T) {
	g := newRailRig(t, false)
	b := proposalBody()
	b["availability"], b["rail_code"] = "ALWAYS", "FPS_INSTANT"
	for _, k := range []string{"cutoff_time", "holiday_calendar_code", "holiday_calendar_version", "holiday_calendar_digest"} {
		delete(b, k)
	}
	if w := g.do(http.MethodPost, "/v1/banking/rail-calendars", "ops-1", "k-a", b); w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if len(g.hol.calls) != 0 || g.st.snaps[0] != nil {
		t.Fatalf("%v %+v", g.hol.calls, g.st.snaps)
	}
}

func TestTR15b4_Decisions(t *testing.T) {
	g := newRailRig(t, true)
	if w := g.do(http.MethodPost, "/v1/banking/rail-calendars/rp-9/approve", "checker-1", "", map[string]string{"note": " ok "}); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if w := g.do(http.MethodPost, "/v1/banking/rail-calendars/rp-9/reject", "checker-1", "", map[string]string{"note": "wrong cut-off"}); w.Code != http.StatusOK {
		t.Fatalf("%d", w.Code)
	}
	if w := g.do(http.MethodPost, "/v1/banking/rail-calendars/rp-9/revoke", "checker-1", "", map[string]string{"reason": "bank changed cut-off"}); w.Code != http.StatusOK {
		t.Fatalf("%d", w.Code)
	}
	want := []string{"approve|tenant-rail|rp-9|checker-1|ok", "reject|tenant-rail|rp-9|checker-1|wrong cut-off", "revoke|tenant-rail|rp-9|checker-1|bank changed cut-off"}
	if strings.Join(g.st.decisions, ",") != strings.Join(want, ",") {
		t.Fatalf("%v", g.st.decisions)
	}
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars/rp-9/reject", "checker-1", "", map[string]string{"note": " "}), http.StatusBadRequest, "invalid_rail_calendar")
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars/rp-9/revoke", "checker-1", "", map[string]string{}), http.StatusBadRequest, "invalid_rail_calendar")
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars/rp-9/approve", "ops-1", "", map[string]string{}), http.StatusForbidden, "authorization_denied")
	railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars/rp-9/approve", "checker-1", "", "{"), http.StatusBadRequest, "invalid_request_body")
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrRailProfileSelfApproval, http.StatusForbidden, "self_approval_forbidden"},
		{domain.ErrRailProfileNotPending, http.StatusConflict, "rail_calendar_decided"},
		{domain.ErrRailProfileNotRevocable, http.StatusConflict, "rail_calendar_not_active"},
		{domain.ErrRailProfileOverlap, http.StatusConflict, "rail_calendar_overlap"},
		{domain.ErrRailProfileSupersede, http.StatusConflict, "rail_calendar_supersede_invalid"},
		{domain.ErrRailProfileNotFound, http.StatusNotFound, "rail_calendar_not_found"},
		{domain.ErrRailProfileRequestReused, http.StatusConflict, "idempotency_key_conflict"},
		{errors.New("db down"), http.StatusServiceUnavailable, "store_unavailable"},
	} {
		g.st.decideErr = c.err
		railCode(t, g.do(http.MethodPost, "/v1/banking/rail-calendars/rp-9/approve", "checker-1", "", map[string]string{}), c.status, c.code)
	}
}

func TestTR15b4_Reads(t *testing.T) {
	g := newRailRig(t, true)
	if w := g.do(http.MethodGet, "/v1/banking/rail-calendars?bank_identifier=B1&currency_code=gbp&status=active", "ops-1", "", nil); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"profiles":[]`) || g.st.forArgs[0] != "tenant-rail|B1|GBP|ACTIVE" {
		t.Fatalf("%d %s %v", w.Code, w.Body.String(), g.st.forArgs)
	}
	railCode(t, g.do(http.MethodGet, "/v1/banking/rail-calendars?status=LIVE", "ops-1", "", nil), http.StatusBadRequest, "invalid_status")
	railCode(t, g.do(http.MethodGet, "/v1/banking/rail-calendars/rp-1", "ops-1", "", nil), http.StatusNotFound, "rail_calendar_not_found")
	railCode(t, g.do(http.MethodGet, "/v1/banking/rail-calendars", "nobody", "", nil), http.StatusForbidden, "authorization_denied")
}

func TestTR15b4_Eligibility(t *testing.T) {
	g := newRailRig(t, true)
	path := "/v1/banking/rail-calendars/eligibility?bank_identifier=BANKGB2L&currency_code=gbp&execution_date=2027-01-06"
	// an internal system call (treasury-svc) and a person with the read action
	g.st.covering, g.st.anyActive = []domain.RailCalendarProfile{{ProfileID: "rp-1", BankIdentifier: "BANKGB2L", CurrencyCode: "GBP",
		Availability: domain.RailBusinessDays, Timezone: "Europe/London", CutoffTime: "15:30", HolidayCalendar: railSnapshot(),
		EffectiveFrom: "2027-01-01", EffectiveTo: "2027-12-31", ContentDigest: "v1:sha256:p", ValueDateGuaranteed: true}}, true
	for _, w := range []*httptest.ResponseRecorder{
		g.do(http.MethodGet, path, "", "", nil, "X-Source-Channel", "system"),
		g.do(http.MethodGet, path, "ops-1", "", nil),
	} {
		var d domain.RailDecision
		_ = json.Unmarshal(w.Body.Bytes(), &d)
		if w.Code != http.StatusOK || !d.Eligible || !d.DueToday || d.ProfileID != "rp-1" || d.CutoffAt == nil ||
			!d.CutoffAt.Equal(time.Date(2027, 1, 6, 15, 30, 0, 0, time.UTC)) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	if g.st.forArgs[0] != "tenant-rail|BANKGB2L|GBP|2027-01-06" {
		t.Fatalf("%v", g.st.forArgs)
	}
	// a refusal is an answer, not an error
	g.st.covering, g.st.anyActive = nil, false
	w := g.do(http.MethodGet, path, "ops-1", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"eligible":false`) || !strings.Contains(w.Body.String(), `"reason":"calendar_unknown"`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	railCode(t, g.do(http.MethodGet, path, "", "", nil), http.StatusUnauthorized, "identity_missing")
	railCode(t, g.do(http.MethodGet, path, "nobody", "", nil), http.StatusForbidden, "authorization_denied")
	railCode(t, g.do(http.MethodGet, strings.Replace(path, "2027-01-06", "2027-1-6", 1), "ops-1", "", nil), http.StatusBadRequest, "invalid_execution_date")
	railCode(t, g.do(http.MethodGet, strings.Replace(path, "gbp", "pounds", 1), "ops-1", "", nil), http.StatusBadRequest, "invalid_request")
	railCode(t, g.do(http.MethodGet, strings.Replace(path, "BANKGB2L", "", 1), "ops-1", "", nil), http.StatusBadRequest, "invalid_request")
	g.st.forErr = errors.New("db down")
	railCode(t, g.do(http.MethodGet, path, "ops-1", "", nil), http.StatusServiceUnavailable, "store_unavailable")
}
