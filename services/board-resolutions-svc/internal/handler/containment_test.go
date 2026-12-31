package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/board-resolutions-svc/internal/containment"
	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/middleware"
)

// Round 2 Q13 at the handler: a containment switch only blocks; every command it does not block meets its normal gates.

// allowGuard is the "nothing is contained" guard the legacy tests use; production wires the PostgreSQL store.
type allowGuard struct{}

func (allowGuard) Check(context.Context, string, containment.CommandClass) error { return nil }

// scopedGuard contains one (entity, class) pair, or fails as if the configuration could not be read.
type scopedGuard struct {
	entity string
	class  containment.CommandClass
	err    error
	asked  []string
}

func (g *scopedGuard) Check(_ context.Context, entity string, class containment.CommandClass) error {
	g.asked = append(g.asked, entity+"/"+string(class))
	if g.err != nil {
		return g.err
	}
	if entity == g.entity && class == g.class {
		return &containment.ContainedError{SwitchID: "csw-1", Class: class, Purpose: "test"}
	}
	return nil
}

func containmentFixture(t *testing.T, g containment.Guard) (chi.Router, *stubStore) {
	t.Helper()
	s := newStubStore()
	s.resolutions["r-a"] = &domain.BoardResolution{ResolutionID: "r-a", LegalEntityID: "le-A", Status: domain.ResolutionStatusProposed}
	pol := "pol-1"
	open := &domain.BoardResolution{ResolutionID: "r-open", LegalEntityID: "le-A", Status: domain.ResolutionStatusOpen}
	open.Lifecycle.VotingPolicyID = &pol
	s.resolutions["r-open"] = open
	s.resolutions["r-b"] = &domain.BoardResolution{ResolutionID: "r-b", LegalEntityID: "le-B", Status: domain.ResolutionStatusProposed}
	h := New(s, &stubPublisher{}, &stubAuthz{}, &stubEvidenceReq{}, zap.NewNop())
	if g != nil {
		h.WithContainmentGuard(g)
	}
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	return r, s
}

func codeOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	c, _ := m["code"].(string)
	return c
}

func openVotingReq(id string) *http.Request {
	return buildRequest(http.MethodPost, "/v1/resolutions/"+id+"/open-voting", domain.OpenVotingRequest{VotingPolicyID: "pol-1", EntitlementSnapshotID: "snap-1"})
}

func voteReq(id string) *http.Request {
	return buildRequest(http.MethodPost, "/v1/resolutions/"+id+"/vote", domain.CastVoteRequest{Vote: domain.VoteFor, EntitlementID: "ent-" + testPrincipal})
}

func TestContainment_NoGuardWired_RefusesContainedCommands_DefaultDeny(t *testing.T) {
	r, s := containmentFixture(t, nil)
	for name, req := range map[string]*http.Request{"open-voting": openVotingReq("r-a"), "vote": voteReq("r-open")} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != "containment_unavailable" {
			t.Fatalf("%s without a guard: want 503 containment_unavailable, got %d %s", name, w.Code, w.Body.String())
		}
	}
	if s.resolutions["r-a"].Status != domain.ResolutionStatusProposed || len(s.votes["r-open"]) != 0 {
		t.Fatal("a refused command changed state")
	}
}

func TestContainment_ConfigurationError_DeniesRatherThanAllows(t *testing.T) {
	g := &scopedGuard{err: containment.ErrUnavailable}
	r, s := containmentFixture(t, g)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, openVotingReq("r-a"))
	if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != "containment_unavailable" {
		t.Fatalf("guard error must deny: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, voteReq("r-open"))
	if w.Code != http.StatusServiceUnavailable || len(s.votes["r-open"]) != 0 {
		t.Fatalf("a vote was recorded while containment configuration was unreadable: %d", w.Code)
	}
}

func TestContainment_EngagedBlocksOnlyItsClassAndEntity_ReadsAndMitigationContinue(t *testing.T) {
	g := &scopedGuard{entity: "le-A", class: containment.ClassVotingInitiation}
	r, s := containmentFixture(t, g)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, openVotingReq("r-a"))
	if w.Code != http.StatusLocked || codeOf(t, w) != "containment_active" {
		t.Fatalf("contained open-voting: want 423 containment_active, got %d %s", w.Code, w.Body.String())
	}
	if s.resolutions["r-a"].Status != domain.ResolutionStatusProposed {
		t.Fatal("voting opened while contained")
	}

	// restart-voting is initiation too
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r-a/restart-voting", map[string]any{}))
	if w.Code != http.StatusLocked {
		t.Fatalf("contained restart-voting: want 423, got %d %s", w.Code, w.Body.String())
	}

	// another entity is untouched (the command proceeds to its own checks; it is not refused by containment)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, openVotingReq("r-b"))
	if w.Code == http.StatusLocked || codeOf(t, w) == "containment_unavailable" {
		t.Fatalf("a switch on le-A blocked le-B: %d %s", w.Code, w.Body.String())
	}

	// another class on the same entity is untouched: the vote is not refused by containment
	w = httptest.NewRecorder()
	r.ServeHTTP(w, voteReq("r-open"))
	if w.Code == http.StatusLocked {
		t.Fatalf("a VOTING_INITIATION switch blocked VOTE_CAST: %d %s", w.Code, w.Body.String())
	}

	// reads and the lawful-mitigation / reconciliation commands are never gated
	for _, p := range []string{"/v1/resolutions/r-a", "/v1/resolutions/r-open/votes", "/v1/resolutions/r-open/roster", "/v1/resolutions/r-open/quorum", "/v1/meetings"} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, buildRequest(http.MethodGet, p, nil))
		if w.Code == http.StatusLocked || w.Code == http.StatusServiceUnavailable {
			t.Fatalf("read %s refused while contained: %d", p, w.Code)
		}
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r-open/close-voting", map[string]any{}))
	if w.Code == http.StatusLocked || codeOf(t, w) == "containment_unavailable" {
		t.Fatalf("close-voting is RESOLUTION_CERTIFICATION, not VOTING_INITIATION, and must not be refused by a VOTING_INITIATION switch: %d %s", w.Code, w.Body.String())
	}
}

func TestContainment_VoteCastBlocked_ThenNormalGatesStillApplyWhenLifted(t *testing.T) {
	g := &scopedGuard{entity: "le-A", class: containment.ClassVoteCast}
	r, s := containmentFixture(t, g)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, voteReq("r-open"))
	if w.Code != http.StatusLocked || len(s.votes["r-open"]) != 0 {
		t.Fatalf("contained vote: want 423 and nothing recorded, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r-open/consent", map[string]string{"consent": "GIVEN"}))
	if w.Code != http.StatusLocked {
		t.Fatalf("contained written consent: want 423, got %d %s", w.Code, w.Body.String())
	}

	// Lifting the switch adds nothing: a request that fails a normal gate still fails it (no policy => closed)
	g.entity = ""
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r-a/open-voting", domain.OpenVotingRequest{}))
	if w.Code != http.StatusUnprocessableEntity || codeOf(t, w) != domain.ErrVotingPolicyRequired.Code {
		t.Fatalf("an un-contained open-voting without a voting policy must still be refused: %d %s", w.Code, w.Body.String())
	}
}

func TestContainment_GuardIsAskedWithTheResolutionsEntity(t *testing.T) {
	g := &scopedGuard{}
	r, _ := containmentFixture(t, g)
	r.ServeHTTP(httptest.NewRecorder(), openVotingReq("r-b"))
	if len(g.asked) != 1 || g.asked[0] != "le-B/VOTING_INITIATION" {
		t.Fatalf("guard asked %v, want the resolution's own entity and class", g.asked)
	}
}

// --- the /v1/containment-switches API ---

type fakeBackend struct {
	containment.Backend
	approveCalls int
	sw           *containment.Switch
}

func (f *fakeBackend) Get(context.Context, string) (*containment.Switch, error) { return f.sw, nil }
func (f *fakeBackend) Approve(_ context.Context, _ string, _ int64, _ containment.Audit) (*containment.Switch, error) {
	f.approveCalls++
	return f.sw, nil
}

func containmentAPIRouter(api *containment.API) chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	containment.Routes(r, api)
	return r
}

func TestContainmentAPI_UnwiredIsUnavailable_DeniedIsForbidden_VersionIsMandatory(t *testing.T) {
	w := httptest.NewRecorder()
	containmentAPIRouter(&containment.API{}).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != "containment_unavailable" {
		t.Fatalf("unwired API: %d %s", w.Code, w.Body.String())
	}

	fb := &fakeBackend{sw: &containment.Switch{SwitchID: "s1", LegalEntityID: "le-A", Status: containment.StatusProposed, RowVersion: 1}}
	var asked []string
	api := &containment.API{Backend: fb, Authorize: func(_ context.Context, _, entity, action string) error {
		asked = append(asked, entity+"/"+action)
		if action == containment.ActionApprove {
			return containment.ErrDenied
		}
		return nil
	}}
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusForbidden || fb.approveCalls != 0 || len(asked) != 1 || asked[0] != "le-A/CONTAINMENT_SWITCH_APPROVE" {
		t.Fatalf("denied approve: %d calls=%d asked=%v", w.Code, fb.approveCalls, asked)
	}

	api.Authorize = func(context.Context, string, string, string) error { return nil }
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{}))
	if w.Code != http.StatusPreconditionRequired || codeOf(t, w) != "expected_version_required" || fb.approveCalls != 0 {
		t.Fatalf("approve without expected_version: %d %s", w.Code, w.Body.String())
	}

	api.Authorize = func(context.Context, string, string, string) error { return errors.New("authz down") }
	w = httptest.NewRecorder()
	containmentAPIRouter(api).ServeHTTP(w, buildRequest(http.MethodPost, "/v1/containment-switches/s1/approve", map[string]any{"expected_version": 1}))
	if w.Code != http.StatusServiceUnavailable || fb.approveCalls != 0 {
		t.Fatalf("authorization outage must refuse: %d", w.Code)
	}
}
