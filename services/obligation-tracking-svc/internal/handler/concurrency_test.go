package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// versionedStore makes the stub behave like the PgStore for optimistic concurrency: the expected version on the
// context is checked before the change, and a successful change bumps row_version.
type versionedStore struct{ *stubStore }

func (s *versionedStore) check(ctx context.Context, id string) error {
	o, ok := s.obligations[id]
	if !ok {
		return domain.ErrObligationNotFound
	}
	if exp, has := store.ExpectedVersionFrom(ctx); has && exp != o.RowVersion {
		return domain.VersionConflict{Current: o.RowVersion}
	}
	return nil
}

func (s *versionedStore) bumped(id string, o *domain.Obligation, err error) (*domain.Obligation, error) {
	if err == nil {
		s.obligations[id].RowVersion++
		o.RowVersion = s.obligations[id].RowVersion
	}
	return o, err
}

func (s *versionedStore) UpdateObligation(ctx context.Context, o *domain.Obligation) error {
	if err := s.check(ctx, o.ObligationID); err != nil {
		return err
	}
	rv := s.obligations[o.ObligationID].RowVersion
	err := s.stubStore.UpdateObligation(ctx, o)
	if err == nil {
		o.RowVersion = rv + 1
		s.obligations[o.ObligationID].RowVersion = rv + 1
	}
	return err
}
func (s *versionedStore) ValidateExtractedObligation(ctx context.Context, id, by string) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.ValidateExtractedObligation(ctx, id, by)
	return s.bumped(id, o, err)
}
func (s *versionedStore) Schedule(ctx context.Context, id string, req *domain.ScheduleObligationRequest) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.Schedule(ctx, id, req)
	return s.bumped(id, o, err)
}
func (s *versionedStore) MarkDue(ctx context.Context, id, by string) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.MarkDue(ctx, id, by)
	return s.bumped(id, o, err)
}
func (s *versionedStore) MarkInProgress(ctx context.Context, id, by string) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.MarkInProgress(ctx, id, by)
	return s.bumped(id, o, err)
}
func (s *versionedStore) Complete(ctx context.Context, id, by string) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.Complete(ctx, id, by)
	return s.bumped(id, o, err)
}
func (s *versionedStore) Waive(ctx context.Context, id string, req *domain.WaiveObligationRequest) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.Waive(ctx, id, req)
	return s.bumped(id, o, err)
}
func (s *versionedStore) RecordBreach(ctx context.Context, id string, req *domain.RecordBreachRequest) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.RecordBreach(ctx, id, req)
	return s.bumped(id, o, err)
}
func (s *versionedStore) Dispute(ctx context.Context, id string, req *domain.DisputeObligationRequest) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.Dispute(ctx, id, req)
	return s.bumped(id, o, err)
}
func (s *versionedStore) Supersede(ctx context.Context, id, by string) (*domain.Obligation, error) {
	if err := s.check(ctx, id); err != nil {
		return nil, err
	}
	o, err := s.stubStore.Supersede(ctx, id, by)
	return s.bumped(id, o, err)
}

type versionRoute struct {
	name   string
	method string
	suffix string
	from   domain.ObligationStatus // status the obligation starts in
	body   map[string]any
	to     domain.ObligationStatus // status after a successful call
}

var versionRoutes = []versionRoute{
	{"update", http.MethodPut, "", domain.ObligationStatusPlanned, map[string]any{"title": "new title"}, domain.ObligationStatusPlanned},
	{"validate", http.MethodPost, "/validate", domain.ObligationStatusCandidate, nil, domain.ObligationStatusPlanned},
	{"schedule", http.MethodPost, "/schedule", domain.ObligationStatusPlanned, map[string]any{"trigger_description": "t", "calculation_method": "c"}, domain.ObligationStatusActive},
	{"mark-due", http.MethodPost, "/mark-due", domain.ObligationStatusActive, nil, domain.ObligationStatusDue},
	{"mark-in-progress", http.MethodPost, "/mark-in-progress", domain.ObligationStatusDue, nil, domain.ObligationStatusInProgress},
	{"complete", http.MethodPost, "/complete", domain.ObligationStatusActive, nil, domain.ObligationStatusSatisfied},
	{"waive", http.MethodPost, "/waive", domain.ObligationStatusActive, map[string]any{"waiver_authority_reference": "board-res-1"}, domain.ObligationStatusWaived},
	{"record-breach", http.MethodPost, "/record-breach", domain.ObligationStatusActive, map[string]any{"breach_note": "late"}, domain.ObligationStatusBreached},
	{"dispute", http.MethodPost, "/dispute", domain.ObligationStatusActive, map[string]any{"dispute_reason": "disagree"}, domain.ObligationStatusDisputed},
	{"supersede", http.MethodPost, "/supersede", domain.ObligationStatusActive, map[string]any{"superseded_by": "obl-new"}, domain.ObligationStatusSuperseded},
}

func versionedRouter(rt versionRoute) (*versionedStore, http.Handler) {
	st := &versionedStore{newStubStore()}
	st.obligations["obl-1"] = &domain.Obligation{ObligationID: "obl-1", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: rt.from, CreatedBy: "creator-01", ObligationType: domain.ObligationTypeContractual, RowVersion: 3}
	r := chi.NewRouter()
	RegisterRoutes(r, New(st, &stubAuthzClient{}, zap.NewNop()))
	return st, r
}

// call sends the route's request as another principal than the creator (segregation of duties). expected, when
// non-nil, goes in the body; header, when non-empty, in X-Expected-Version.
func (rt versionRoute) call(r http.Handler, expected any, header string) *httptest.ResponseRecorder {
	body := map[string]any{}
	for k, v := range rt.body {
		body[k] = v
	}
	if expected != nil {
		body["expected_version"] = expected
	}
	var send any = body
	if len(body) == 0 {
		send = nil
	}
	req := as(buildRequest(rt.method, "/v1/obligations/obl-1"+rt.suffix, send), "approver-02")
	if header != "" {
		req.Header.Set(HeaderExpectedVersion, header)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func rowVersionOf(t *testing.T, w *httptest.ResponseRecorder) float64 {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(strings.NewReader(w.Body.String())).Decode(&m); err != nil {
		t.Fatalf("decode: %v — %s", err, w.Body.String())
	}
	v, _ := m["row_version"].(float64)
	return v
}

func TestExpectedVersion_Match_Succeeds_AndReturnsNewRowVersion(t *testing.T) {
	for _, rt := range versionRoutes {
		for _, via := range []string{"body", "header"} {
			st, r := versionedRouter(rt)
			var w *httptest.ResponseRecorder
			if via == "body" {
				w = rt.call(r, 3, "")
			} else {
				w = rt.call(r, nil, "3")
			}
			if w.Code != http.StatusOK {
				t.Fatalf("%s via %s: want 200, got %d — %s", rt.name, via, w.Code, w.Body.String())
			}
			if got := rowVersionOf(t, w); got != 4 {
				t.Fatalf("%s via %s: response row_version = %v, want 4", rt.name, via, got)
			}
			if st.obligations["obl-1"].Status != rt.to {
				t.Fatalf("%s via %s: status = %s, want %s", rt.name, via, st.obligations["obl-1"].Status, rt.to)
			}
		}
	}
}

func TestExpectedVersion_Mismatch_Returns409_AndChangesNothing(t *testing.T) {
	for _, rt := range versionRoutes {
		for _, via := range []string{"body", "header"} {
			st, r := versionedRouter(rt)
			var w *httptest.ResponseRecorder
			if via == "body" {
				w = rt.call(r, 2, "")
			} else {
				w = rt.call(r, nil, "2")
			}
			got := rowVersionOf(t, w)
			assertCoded(t, w, http.StatusConflict, "version_conflict")
			if got != 3 {
				t.Fatalf("%s via %s: conflict body row_version = %v, want the current 3", rt.name, via, got)
			}
			o := st.obligations["obl-1"]
			if o.Status != rt.from || o.RowVersion != 3 {
				t.Fatalf("%s via %s: a refused write changed the obligation: status=%s row_version=%d", rt.name, via, o.Status, o.RowVersion)
			}
		}
	}
}

func TestExpectedVersion_Absent_BehavesAsBefore(t *testing.T) {
	for _, rt := range versionRoutes {
		st, r := versionedRouter(rt)
		w := rt.call(r, nil, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: want 200 without expected_version, got %d — %s", rt.name, w.Code, w.Body.String())
		}
		if st.obligations["obl-1"].Status != rt.to {
			t.Fatalf("%s: status = %s, want %s", rt.name, st.obligations["obl-1"].Status, rt.to)
		}
	}
}

func TestExpectedVersion_Malformed_Returns400_BeforeTheStore(t *testing.T) {
	bodies := []any{0, -1, 1.5, "abc", "3", true}
	headers := []string{"0", "-2", "abc", "1.5"}
	for _, rt := range versionRoutes {
		for _, b := range bodies {
			st, r := versionedRouter(rt)
			w := rt.call(r, b, "")
			assertCoded(t, w, http.StatusBadRequest, "invalid_expected_version")
			if st.writes != 0 {
				t.Fatalf("%s body %v: a malformed expected_version reached the store", rt.name, b)
			}
		}
		for _, h := range headers {
			st, r := versionedRouter(rt)
			w := rt.call(r, nil, h)
			assertCoded(t, w, http.StatusBadRequest, "invalid_expected_version")
			if st.writes != 0 {
				t.Fatalf("%s header %q: a malformed X-Expected-Version reached the store", rt.name, h)
			}
		}
	}
	// body and header that disagree are refused too
	rt := versionRoutes[3]
	_, r := versionedRouter(rt)
	assertCoded(t, rt.call(r, 3, "4"), http.StatusBadRequest, "invalid_expected_version")
}
