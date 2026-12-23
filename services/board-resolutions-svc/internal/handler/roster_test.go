package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/board-resolutions-svc/internal/authz"
	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/middleware"
	"zoiko.io/board-resolutions-svc/internal/registerclient"
)

// --- stubStore: RosterStore ---

func (s *stubStore) RecordRosterSnapshot(_ context.Context, resolutionID string, snap *domain.RosterSnapshot) error {
	r, ok := s.resolutions[resolutionID]
	if !ok {
		return domain.ErrResolutionNotFound
	}
	if r.Status != domain.ResolutionStatusDraft && r.Status != domain.ResolutionStatusProposed {
		return domain.ErrRosterSyncNotAllowed
	}
	if s.snapshots == nil {
		s.snapshots = map[string][]domain.RosterSnapshot{}
	}
	snap.SnapshotID = fmt.Sprintf("snap-%d", len(s.snapshots[resolutionID])+1)
	snap.ResolutionID = resolutionID
	snap.LegalEntityID = r.LegalEntityID
	snap.Source = domain.RosterSourceRegister
	snap.IdentityMapping = domain.IdentityMappingUnverified
	snap.FetchedAt = time.Now().UTC()
	s.snapshots[resolutionID] = append(s.snapshots[resolutionID], *snap)
	return nil
}

func (s *stubStore) ListRosterSnapshots(_ context.Context, resolutionID string) ([]domain.RosterSnapshot, error) {
	if _, ok := s.resolutions[resolutionID]; !ok {
		return nil, domain.ErrResolutionNotFound
	}
	return s.snapshots[resolutionID], nil
}

func (s *stubStore) OpenVotingFromSnapshot(ctx context.Context, id, snapshotID string, quorumThreshold int) (*domain.BoardResolution, error) {
	for _, sn := range s.snapshots[id] {
		if sn.SnapshotID != snapshotID {
			continue
		}
		if sn.Status != domain.RosterStatusRegister {
			return nil, domain.ErrRosterSnapshotUnusable
		}
		res, err := s.OpenVoting(ctx, id, sn.VoterIDs(), quorumThreshold, sn.AsOf)
		if err == nil {
			res.Lifecycle.RosterVerification = domain.MarkerRegisterSourced
			res.Lifecycle.RosterSnapshotID = &snapshotID
		}
		return res, err
	}
	return nil, domain.ErrRosterSnapshotNotFound
}

// stubRegister is the register fake: a canned result or error, and a record of what it was asked.
type stubRegister struct {
	result  *registerclient.Result
	err     error
	calls   int
	gotAsOf string
	gotInc  []string
	gotEnt  string
}

func (g *stubRegister) FetchRoster(_ context.Context, _, _, legalEntityID, _, asOf string, include []string) (*registerclient.Result, error) {
	g.calls++
	g.gotAsOf, g.gotInc, g.gotEnt = asOf, include, legalEntityID
	return g.result, g.err
}

func rosterFixture(t *testing.T, reg *stubRegister, az *stubAuthz, status domain.ResolutionStatus) (http.Handler, *stubStore, *stubPublisher) {
	t.Helper()
	s := newStubStore()
	pub := &stubPublisher{}
	s.resolutions["r1"] = &domain.BoardResolution{ResolutionID: "r1", LegalEntityID: "le-1", Status: status}
	h := New(s, pub, az, &stubEvidenceReq{}, zap.NewNop()).WithContainmentGuard(allowGuard{})
	if reg != nil {
		h.WithRegister(reg)
	}
	return routerFor(h), s, pub
}

func okResult() *registerclient.Result {
	q := int64(10)
	return &registerclient.Result{
		Entries: []domain.RosterEntry{
			{VoterID: "p-b", Capacity: domain.CapacityDirector, SourceRef: "a-2"},
			{VoterID: "p-a", Capacity: domain.CapacityDirector, SourceRef: "a-1"},
			{VoterID: "p-a", Capacity: domain.CapacityShareholder, SourceRef: "sc-1", Quantity: &q},
		},
		SourceHash: strings.Repeat("a", 64), SourceVersion: `DIRECTORS="v1"`,
	}
}

func TestRosterSync_NotConfigured_RecordsNothing(t *testing.T) {
	az := &stubAuthz{}
	h, s, pub := rosterFixture(t, nil, az, domain.ResolutionStatusProposed)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r1/roster-sync", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"NOT_CONFIGURED"`) || !strings.Contains(w.Body.String(), `"roster_verification":"UNVERIFIED"`) {
		t.Fatalf("want 200 NOT_CONFIGURED, got %d %s", w.Code, w.Body.String())
	}
	if len(s.snapshots["r1"]) != 0 || len(pub.published) != 0 {
		t.Fatalf("NOT_CONFIGURED must record and emit nothing: %v %v", s.snapshots, pub.published)
	}
}

func TestRosterSync_Register_RecordsSnapshotWithProvenanceAndEmits(t *testing.T) {
	reg := &stubRegister{result: okResult()}
	az := &stubAuthz{}
	h, s, pub := rosterFixture(t, reg, az, domain.ResolutionStatusProposed)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r1/roster-sync",
		map[string]interface{}{"include": []string{"VOTING_SHAREHOLDERS", "DIRECTORS"}, "as_of": "2026-06-30"}))
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d %s", w.Code, w.Body.String())
	}
	snaps := s.snapshots["r1"]
	if len(snaps) != 1 {
		t.Fatalf("want 1 snapshot, got %d", len(snaps))
	}
	sn := snaps[0]
	if sn.Status != domain.RosterStatusRegister || sn.AsOf != "2026-06-30" || sn.SourceHash == "" || sn.RosterHash != domain.HashEntries(sn.Entries) ||
		sn.FetchedBy != testPrincipal || sn.IdentityMapping != domain.IdentityMappingUnverified || sn.SourceVersion == "" {
		t.Fatalf("snapshot provenance wrong: %+v", sn)
	}
	if got := sn.VoterIDs(); len(got) != 2 || got[0] != "p-a" || got[1] != "p-b" {
		t.Fatalf("voter ids not distinct+sorted: %v", got)
	}
	if reg.gotEnt != "le-1" || reg.gotAsOf != "2026-06-30" || len(reg.gotInc) != 2 || reg.gotInc[0] != "DIRECTORS" {
		t.Fatalf("register asked the wrong question: %+v", reg)
	}
	if len(az.calls) != 1 || az.calls[0] != "RESOLUTION_ROSTER_SYNC" {
		t.Fatalf("authz calls: %v", az.calls)
	}
	if len(pub.published) != 1 || pub.published[0] != "resolution.roster_synced" {
		t.Fatalf("events: %v", pub.published)
	}
}

func TestRosterSync_RegisterFailure_IsNotChecked_AndFailsClosed(t *testing.T) {
	reg := &stubRegister{err: fmt.Errorf("%w: /v1/board answered 500", registerclient.ErrRegisterUnavailable)}
	h, s, pub := rosterFixture(t, reg, &stubAuthz{}, domain.ResolutionStatusProposed)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r1/roster-sync", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"status":"NOT_CHECKED"`) {
		t.Fatalf("want 503 NOT_CHECKED, got %d %s", w.Code, w.Body.String())
	}
	snaps := s.snapshots["r1"]
	if len(snaps) != 1 || snaps[0].Status != domain.RosterStatusNotChecked || len(snaps[0].Entries) != 0 || snaps[0].FailureReason == "" {
		t.Fatalf("failed attempt must be recorded without entries: %+v", snaps)
	}
	if len(pub.published) != 0 {
		t.Fatalf("a failed read must not emit roster_synced: %v", pub.published)
	}

	// A NOT_CHECKED snapshot can never open voting.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r1/open-voting",
		map[string]interface{}{"roster_snapshot_id": snaps[0].SnapshotID, "quorum_threshold": 1}))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422 for a NOT_CHECKED snapshot, got %d %s", w.Code, w.Body.String())
	}
}

func TestRosterSync_Refusals(t *testing.T) {
	cases := []struct {
		name   string
		status domain.ResolutionStatus
		az     *stubAuthz
		body   interface{}
		want   int
	}{
		{"denied", domain.ResolutionStatusProposed, &stubAuthz{err: authz.ErrAuthorizationDenied}, nil, http.StatusForbidden},
		{"authz down", domain.ResolutionStatusProposed, &stubAuthz{err: errors.New("x")}, nil, http.StatusServiceUnavailable},
		{"bad include", domain.ResolutionStatusProposed, &stubAuthz{}, map[string]interface{}{"include": []string{"EVERYONE"}}, http.StatusBadRequest},
		{"bad as_of", domain.ResolutionStatusProposed, &stubAuthz{}, map[string]interface{}{"as_of": "soon"}, http.StatusBadRequest},
		{"already open", domain.ResolutionStatusOpen, &stubAuthz{}, nil, http.StatusConflict},
	}
	for _, c := range cases {
		reg := &stubRegister{result: okResult()}
		h, s, _ := rosterFixture(t, reg, c.az, c.status)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r1/roster-sync", c.body))
		if w.Code != c.want {
			t.Errorf("%s: want %d, got %d %s", c.name, c.want, w.Code, w.Body.String())
		}
		if reg.calls != 0 || len(s.snapshots["r1"]) != 0 {
			t.Errorf("%s: register must not be called nor anything recorded", c.name)
		}
	}
}

func TestOpenVoting_LegacyRosterSnapshot_IsNoLongerAWayToOpenVoting(t *testing.T) {
	reg := &stubRegister{result: okResult()}
	h, s, _ := rosterFixture(t, reg, &stubAuthz{}, domain.ResolutionStatusProposed)
	h.ServeHTTP(httptest.NewRecorder(), buildRequest(http.MethodPost, "/v1/resolutions/r1/roster-sync", nil))
	id := s.snapshots["r1"][0].SnapshotID

	// A register-sourced roster snapshot is roster preview only now: without a voting policy it cannot open voting.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r1/open-voting",
		map[string]interface{}{"roster_snapshot_id": id, "quorum_threshold": 2}))
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"voting_policy_required"`) {
		t.Fatalf("want 422 voting_policy_required, got %d %s", w.Code, w.Body.String())
	}
	if len(s.roster["r1"]) != 0 || s.resolutions["r1"].Status != domain.ResolutionStatusProposed {
		t.Fatalf("a refused open must freeze nothing: %v %s", s.roster["r1"], s.resolutions["r1"].Status)
	}

	// With a policy, the legacy roster fields may not be mixed in.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r1/open-voting",
		map[string]interface{}{"voting_policy_id": "pol-1", "entitlement_snapshot_id": "snap-1", "roster_snapshot_id": id}))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for mixed inputs, got %d %s", w.Code, w.Body.String())
	}
}

func TestOpenVoting_AssertedRoster_FailsClosedWithoutPolicy(t *testing.T) {
	h, s, _ := rosterFixture(t, nil, &stubAuthz{}, domain.ResolutionStatusProposed)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r1/open-voting",
		map[string]interface{}{"voter_principal_ids": []string{"d1", "d2"}, "quorum_threshold": 1}))
	if w.Code != http.StatusUnprocessableEntity || len(s.roster["r1"]) != 0 {
		t.Fatalf("an asserted roster must no longer open voting: %d %s", w.Code, w.Body.String())
	}
}

func TestListRosterSnapshots(t *testing.T) {
	reg := &stubRegister{result: okResult()}
	h, _, _ := rosterFixture(t, reg, &stubAuthz{}, domain.ResolutionStatusProposed)
	h.ServeHTTP(httptest.NewRecorder(), buildRequest(http.MethodPost, "/v1/resolutions/r1/roster-sync", nil))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, buildRequest(http.MethodGet, "/v1/resolutions/r1/roster-snapshots", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"register":"CONFIGURED"`) || !strings.Contains(w.Body.String(), `"snapshot_id":"snap-1"`) {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
}

// routerFor mounts the routes behind the same tenant middleware the server uses.
func routerFor(h *Handler) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.TenantContextMiddleware)
	RegisterRoutes(r, h)
	return r
}
