package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/middleware"
)

// vStore makes the stub honour the optional expected version the way PgStore does: compared with the row's current
// row_version before the change, which then bumps it.
type vStore struct{ *stubStore }

func (s vStore) ProposeResolution(ctx context.Context, id, who string) (*domain.BoardResolution, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, domain.ErrResolutionNotFound
	}
	if err := domain.CheckExpectedVersion(ctx, r.RowVersion); err != nil {
		return nil, err
	}
	res, err := s.stubStore.ProposeResolution(ctx, id, who)
	if err == nil {
		res.RowVersion++
	}
	return res, err
}

func (s vStore) TransitionMeeting(ctx context.Context, id string, a domain.MeetingAction, who string, req domain.MeetingTransitionRequest) (*domain.BoardMeeting, error) {
	m, ok := s.meetings[id]
	if !ok {
		return nil, domain.ErrMeetingNotFound
	}
	if err := domain.CheckExpectedVersion(ctx, m.RowVersion); err != nil {
		return nil, err
	}
	res, err := s.stubStore.TransitionMeeting(ctx, id, a, who, req)
	if err == nil {
		res.RowVersion++
	}
	return res, err
}

func versionRouter(s *stubStore) chi.Router {
	h := New(vStore{s}, &stubPublisher{}, &stubAuthz{}, &stubEvidenceReq{}, zap.NewNop()).WithContainmentGuard(allowGuard{})
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	return r
}

func versionedReq(path string, body interface{}, header string) *http.Request {
	req := buildRequest(http.MethodPost, path, body)
	if header != "" {
		req.Header.Set("X-Expected-Version", header)
	}
	return req
}

func decodeMap(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("not json: %s", w.Body.String())
	}
	return m
}

func TestExpectedVersion_Resolution_MatchMismatchAbsentMalformed(t *testing.T) {
	s := newStubStore()
	r := versionRouter(s)
	draft := func() {
		s.resolutions["r1"] = &domain.BoardResolution{ResolutionID: "r1", LegalEntityID: "le-1", Status: domain.ResolutionStatusDraft, RowVersion: 3}
	}
	path := "/v1/resolutions/r1/propose"

	// absent: behaviour as before, new row_version returned
	draft()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq(path, nil, ""))
	if w.Code != http.StatusOK || decodeMap(t, w)["row_version"].(float64) != 4 {
		t.Fatalf("absent: %d %s", w.Code, w.Body.String())
	}

	// match via body
	draft()
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq(path, map[string]int{"expected_version": 3}, ""))
	if w.Code != http.StatusOK || decodeMap(t, w)["row_version"].(float64) != 4 {
		t.Fatalf("body match: %d %s", w.Code, w.Body.String())
	}

	// match via header
	draft()
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq(path, nil, "3"))
	if w.Code != http.StatusOK {
		t.Fatalf("header match: %d %s", w.Code, w.Body.String())
	}

	// mismatch: 409, code and current row_version, nothing changed
	for name, req := range map[string]*http.Request{
		"body":   versionedReq(path, map[string]int{"expected_version": 2}, ""),
		"header": versionedReq(path, nil, "2"),
	} {
		draft()
		w = httptest.NewRecorder()
		r.ServeHTTP(w, req)
		m := decodeMap(t, w)
		if w.Code != http.StatusConflict || m["code"] != "version_conflict" || m["error"] != "version_conflict" || m["row_version"].(float64) != 3 {
			t.Fatalf("mismatch via %s: %d %s", name, w.Code, w.Body.String())
		}
		if s.resolutions["r1"].Status != domain.ResolutionStatusDraft || s.resolutions["r1"].RowVersion != 3 {
			t.Fatalf("mismatch via %s changed the resolution: %+v", name, s.resolutions["r1"])
		}
	}

	// malformed: 400, nothing changed
	for name, req := range map[string]*http.Request{
		"zero body":       versionedReq(path, map[string]int{"expected_version": 0}, ""),
		"negative body":   versionedReq(path, map[string]int{"expected_version": -4}, ""),
		"string body":     versionedReq(path, map[string]string{"expected_version": "abc"}, ""),
		"float body":      versionedReq(path, map[string]float64{"expected_version": 1.5}, ""),
		"non-int header":  versionedReq(path, nil, "abc"),
		"zero header":     versionedReq(path, nil, "0"),
		"header vs body":  versionedReq(path, map[string]int{"expected_version": 3}, "4"),
		"negative header": versionedReq(path, nil, "-1"),
	} {
		draft()
		w = httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
		if s.resolutions["r1"].Status != domain.ResolutionStatusDraft {
			t.Fatalf("%s changed the resolution", name)
		}
	}
}

func TestExpectedVersion_MeetingTransition(t *testing.T) {
	s := newStubStore()
	r := versionRouter(s)
	s.meetings["m1"] = &domain.BoardMeeting{MeetingID: "m1", LegalEntityID: "le-1", Status: domain.MeetingStatusScheduled, RowVersion: 5}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq("/v1/meetings/m1/start", nil, "4"))
	if w.Code != http.StatusConflict || decodeMap(t, w)["row_version"].(float64) != 5 || s.meetings["m1"].Status != domain.MeetingStatusScheduled {
		t.Fatalf("mismatch: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq("/v1/meetings/m1/start", nil, "x"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed: %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq("/v1/meetings/m1/adjourn", map[string]interface{}{"expected_version": 5}, ""))
	if w.Code != http.StatusConflict { // adjourn from SCHEDULED is illegal: version matched, state machine refuses
		t.Fatalf("illegal move: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq("/v1/meetings/m1/start", map[string]interface{}{"expected_version": 5}, ""))
	if w.Code != http.StatusOK || decodeMap(t, w)["row_version"].(float64) != 6 {
		t.Fatalf("match: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq("/v1/meetings/m1/adjourn", nil, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("absent: %d %s", w.Code, w.Body.String())
	}
}

// Execute checks the stated version before the evidence gate runs, so a stale caller does not trigger an evaluation.
func TestExpectedVersion_Execute_StaleIsRefusedBeforeEvidence(t *testing.T) {
	s := newStubStore()
	r := versionRouter(s)
	s.resolutions["r1"] = &domain.BoardResolution{ResolutionID: "r1", LegalEntityID: "le-1", Category: domain.ResolutionCategoryFinancial,
		Status: domain.ResolutionStatusPassed, CreatedBy: "drafter-1", RowVersion: 7}
	body := domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "doc-1"}

	req := buildRequestAs(http.MethodPost, "/v1/resolutions/r1/execute", body, "signer-1", testTenant)
	req.Header.Set("X-Expected-Version", "6")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict || decodeMap(t, w)["row_version"].(float64) != 7 || s.resolutions["r1"].Status != domain.ResolutionStatusPassed {
		t.Fatalf("stale execute: %d %s", w.Code, w.Body.String())
	}

	v := int64(7)
	body.ExpectedVersion = &v
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequestAs(http.MethodPost, "/v1/resolutions/r1/execute", body, "signer-1", testTenant))
	if w.Code != http.StatusOK {
		t.Fatalf("matching execute: %d %s", w.Code, w.Body.String())
	}
}

// REQUIRE_EXPECTED_VERSION on: a versioned command that states no version is refused with 428 and changes nothing; a
// stated version still works, a stale one is 409 and a malformed one 400.
func TestExpectedVersion_RequiredMode(t *testing.T) {
	domain.SetRequireExpectedVersion(true)
	defer domain.SetRequireExpectedVersion(false)
	s := newStubStore()
	r := versionRouter(s)
	draft := func() {
		s.resolutions["r1"] = &domain.BoardResolution{ResolutionID: "r1", LegalEntityID: "le-1", Status: domain.ResolutionStatusDraft, RowVersion: 3}
	}
	path := "/v1/resolutions/r1/propose"

	draft()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq(path, nil, ""))
	m := decodeMap(t, w)
	if w.Code != http.StatusPreconditionRequired || m["code"] != "expected_version_required" {
		t.Fatalf("absent: %d %s", w.Code, w.Body.String())
	}
	if s.resolutions["r1"].Status != domain.ResolutionStatusDraft || s.resolutions["r1"].RowVersion != 3 {
		t.Fatalf("a refused command changed the resolution: %+v", s.resolutions["r1"])
	}
	for name, req := range map[string]*http.Request{
		"body":   versionedReq(path, map[string]int{"expected_version": 3}, ""),
		"header": versionedReq(path, nil, "3"),
	} {
		draft()
		w = httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	draft()
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq(path, map[string]int{"expected_version": 2}, ""))
	if w.Code != http.StatusConflict {
		t.Fatalf("stale: %d %s", w.Code, w.Body.String())
	}
	draft()
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq(path, map[string]int{"expected_version": 0}, ""))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed: %d %s", w.Code, w.Body.String())
	}

	// a meeting command is under the same rule
	s.meetings["m1"] = &domain.BoardMeeting{MeetingID: "m1", RowVersion: 3}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, versionedReq("/v1/meetings/m1/start", nil, ""))
	if w.Code != http.StatusPreconditionRequired {
		t.Fatalf("meeting without a version: %d %s", w.Code, w.Body.String())
	}
}
