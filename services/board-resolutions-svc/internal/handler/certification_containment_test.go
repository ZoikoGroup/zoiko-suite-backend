package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/board-resolutions-svc/internal/containment"
	"zoiko.io/board-resolutions-svc/internal/domain"
)

// L20 (directive ZS-LEG-DEC-055): certifying a resolution is a stoppable command class. Read-only snapshots stay available.

func TestContainment_ResolutionCertificationClassIsKnown(t *testing.T) {
	if !containment.ValidClass(containment.ClassResolutionCertification) || string(containment.ClassResolutionCertification) != "RESOLUTION_CERTIFICATION" {
		t.Fatal("RESOLUTION_CERTIFICATION is not a stoppable class")
	}
	if containment.ValidClass("CERTIFICATION") {
		t.Fatal("an unlisted class was accepted")
	}
}

func TestContainment_CertificationBlocked_CloseVotingRefusedBeforeAnyStateChange(t *testing.T) {
	g := &scopedGuard{entity: "le-A", class: containment.ClassResolutionCertification}
	r, s := containmentFixture(t, g)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r-open/close-voting", map[string]any{}))
	if w.Code != http.StatusLocked || codeOf(t, w) != "containment_active" {
		t.Fatalf("contained close-voting: want 423 containment_active, got %d %s", w.Code, w.Body.String())
	}
	if s.resolutions["r-open"].Status != domain.ResolutionStatusOpen {
		t.Fatal("a resolution was certified while certification was contained")
	}
	if len(g.asked) != 1 || g.asked[0] != "le-A/RESOLUTION_CERTIFICATION" {
		t.Fatalf("guard asked %v, want the resolution's own entity and RESOLUTION_CERTIFICATION", g.asked)
	}

	// verifying an external adoption establishes the decision the same way, so it is stopped too
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r-open/external-adoption/verify", map[string]any{"verification_evidence_ref": "doc-1"}))
	if w.Code != http.StatusLocked {
		t.Fatalf("contained external-adoption verify: want 423, got %d %s", w.Code, w.Body.String())
	}
}

func TestContainment_CertificationSwitchBlocksOnlyCertification_ReadsStayAvailable(t *testing.T) {
	g := &scopedGuard{entity: "le-A", class: containment.ClassResolutionCertification}
	r, _ := containmentFixture(t, g)

	// opening and voting are other classes: not refused by this switch
	for name, req := range map[string]*http.Request{"open-voting": openVotingReq("r-a"), "vote": voteReq("r-open")} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code == http.StatusLocked {
			t.Fatalf("a RESOLUTION_CERTIFICATION switch blocked %s: %d", name, w.Code)
		}
	}
	// another entity is untouched
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r-b/close-voting", map[string]any{}))
	if w.Code == http.StatusLocked {
		t.Fatalf("a switch on le-A blocked le-B: %d", w.Code)
	}
	// read-only snapshots: resolution, ledger, roster, quorum evidence, meetings (the tally and certification reads call no
	// containment guard at all; the stub store cannot serve them)
	for _, p := range []string{"/v1/resolutions/r-open", "/v1/resolutions/r-open/votes", "/v1/resolutions/r-open/roster",
		"/v1/resolutions/r-open/quorum", "/v1/meetings"} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, buildRequest(http.MethodGet, p, nil))
		if w.Code == http.StatusLocked || w.Code == http.StatusServiceUnavailable {
			t.Fatalf("read %s refused while certification is contained: %d %s", p, w.Code, w.Body.String())
		}
	}
}

func TestContainment_CertificationUnreadableConfigurationDenies(t *testing.T) {
	g := &scopedGuard{err: containment.ErrUnavailable}
	r, s := containmentFixture(t, g)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/r-open/close-voting", map[string]any{}))
	if w.Code != http.StatusServiceUnavailable || codeOf(t, w) != "containment_unavailable" {
		t.Fatalf("unreadable containment configuration must deny certification: %d %s", w.Code, w.Body.String())
	}
	if s.resolutions["r-open"].Status != domain.ResolutionStatusOpen {
		t.Fatal("state changed")
	}
}
