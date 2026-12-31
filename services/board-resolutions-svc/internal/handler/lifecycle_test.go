package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/board-resolutions-svc/internal/authz"
	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/evidencereq"
)

// Stub implementations of the lifecycle store surface. The state machine itself is exercised against Postgres in the
// store package; these only let the handler's routing, authorization, evidence gate and events be tested.
func (s *stubStore) ProposeResolution(_ context.Context, id, _ string) (*domain.BoardResolution, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, domain.ErrResolutionNotFound
	}
	if r.Status != domain.ResolutionStatusDraft {
		return nil, domain.ErrNotDraft
	}
	r.Status = domain.ResolutionStatusProposed
	return r, nil
}

func (s *stubStore) AmendResolutionText(_ context.Context, id, _ string, req domain.AmendTextRequest) (*domain.BoardResolution, int, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, 0, domain.ErrResolutionNotFound
	}
	if r.Status.IsFinal() {
		return nil, 0, domain.ErrTextLocked
	}
	if r.Status == domain.ResolutionStatusOpen && r.Lifecycle.VotingPolicyID != nil {
		return nil, 0, domain.ErrControlledRestartRequired
	}
	n := len(s.votes[id])
	s.votes[id] = nil
	r.Content = req.Content
	return r, n, nil
}

func (s *stubStore) DeclareConflict(_ context.Context, id, who string, req domain.DeclareConflictRequest) (*domain.ConflictDeclaration, error) {
	if !s.roster[id][who] {
		return nil, domain.ErrNotEligibleVoter
	}
	return &domain.ConflictDeclaration{ConflictID: "cfl-1", ResolutionID: id, VoterPrincipalID: who, Nature: req.Nature}, nil
}

func (s *stubStore) ApproveMinutes(_ context.Context, id, _ string, _ domain.ApproveMinutesRequest) (*domain.BoardResolution, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, domain.ErrResolutionNotFound
	}
	if !r.Status.IsFinal() {
		return nil, domain.ErrNotDecided
	}
	return r, nil
}

func (s *stubStore) ExecuteResolution(_ context.Context, id, _ string, _ domain.ExecuteResolutionRequest) (*domain.BoardResolution, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, domain.ErrResolutionNotFound
	}
	if r.Status != domain.ResolutionStatusPassed {
		return nil, domain.ErrNotPassedForExecution
	}
	r.Status = domain.ResolutionStatusExecuted
	return r, nil
}

func (s *stubStore) ArchiveResolution(_ context.Context, id, _ string, _ domain.ArchiveRequest) (*domain.BoardResolution, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, domain.ErrResolutionNotFound
	}
	if r.Status != domain.ResolutionStatusFailed && r.Status != domain.ResolutionStatusExecuted && r.Status != domain.ResolutionStatusSuperseded {
		return nil, domain.ErrNotArchivable
	}
	r.Status = domain.ResolutionStatusArchived
	return r, nil
}

func (s *stubStore) GetResolutionEvidence(_ context.Context, id string) (*domain.ResolutionEvidence, error) {
	r, ok := s.resolutions[id]
	if !ok {
		return nil, domain.ErrResolutionNotFound
	}
	return &domain.ResolutionEvidence{Resolution: r, AuthorizationEvidenceOnly: true,
		Verification: domain.EvidenceVerification{VoterPopulation: domain.MarkerUnverified}}, nil
}

func passAResolution(t *testing.T, s *stubStore, r chi.Router, id string) {
	t.Helper()
	openAndVote(t, r, id, "voter-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequestAs(http.MethodPost, "/v1/resolutions/"+id+"/close-voting", domain.CloseVotingRequest{}, "chair-1", testTenant))
	if w.Code != http.StatusOK || s.resolutions[id].Status != domain.ResolutionStatusPassed {
		t.Fatalf("setup: close returned %d %s", w.Code, w.Body.String())
	}
}

func TestLifecycleCommands_AreAuthorized(t *testing.T) {
	s := newStubStore()
	az := &stubAuthz{err: authz.ErrAuthorizationDenied}
	r := newTestRouter(s, &stubPublisher{}, az, &stubEvidenceReq{})
	s.resolutions["res-1"] = &domain.BoardResolution{ResolutionID: "res-1", LegalEntityID: "le-001", Status: domain.ResolutionStatusPassed, CreatedBy: "drafter"}
	for _, p := range []string{"propose", "amend-text", "approve-minutes", "execute", "archive"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/res-1/"+p, map[string]string{"content": "x", "reason": "y",
			"minutes_document_vault_id": "d", "execution_document_vault_id": "d"}))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: expected 403 without the permission, got %d", p, w.Code)
		}
	}
	if len(az.calls) != 5 {
		t.Fatalf("expected 5 permission checks, got %v", az.calls)
	}
}

func TestExecute_PublishesExecutedAsAuthorizationEvidenceOnly(t *testing.T) {
	s := newStubStore()
	pub := &stubPublisher{}
	r := newTestRouter(s, pub, &stubAuthz{}, &stubEvidenceReq{})
	created := createResolution(t, r, "drafter-1")
	passAResolution(t, s, r, created.ResolutionID)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequestAs(http.MethodPost, "/v1/resolutions/"+created.ResolutionID+"/execute",
		domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "doc-signed"}, "signer-1", testTenant))
	if w.Code != http.StatusOK {
		t.Fatalf("execute returned %d %s", w.Code, w.Body.String())
	}
	if !contains(w.Body.String(), `"target_action_performed":false`) {
		t.Fatalf("response does not state that no target action was performed: %s", w.Body.String())
	}
	if !hasEvent(pub, "resolution.executed") {
		t.Fatalf("resolution.executed not published: %v", pub.published)
	}
}

func TestExecute_BySameCreator_Is403_AndMissingEvidence_Is422_AndNeedsDocument(t *testing.T) {
	s := newStubStore()
	er := &stubEvidenceReq{}
	r := newTestRouter(s, &stubPublisher{}, &stubAuthz{}, er)
	created := createResolution(t, r, "drafter-1")
	passAResolution(t, s, r, created.ResolutionID)
	path := "/v1/resolutions/" + created.ResolutionID + "/execute"

	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequestAs(http.MethodPost, path, domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "d"}, "drafter-1", testTenant))
	if w.Code != http.StatusForbidden {
		t.Errorf("self-execution: expected 403, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequestAs(http.MethodPost, path, domain.ExecuteResolutionRequest{}, "signer-1", testTenant))
	if w.Code != http.StatusBadRequest {
		t.Errorf("no document: expected 400, got %d", w.Code)
	}
	er.err = evidencereq.ErrEvidenceMissing
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequestAs(http.MethodPost, path, domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "d"}, "signer-1", testTenant))
	if w.Code != http.StatusUnprocessableEntity {
		t.Errorf("missing evidence: expected 422, got %d", w.Code)
	}
	if s.resolutions[created.ResolutionID].Status != domain.ResolutionStatusPassed {
		t.Error("resolution executed despite missing evidence")
	}
}

func TestAmendText_PublishesInvalidationCount_AndLockedIs409(t *testing.T) {
	s := newStubStore()
	pub := &stubPublisher{}
	r := newTestRouter(s, pub, &stubAuthz{}, &stubEvidenceReq{})
	created := createResolution(t, r, "drafter-1")
	openAndVote(t, r, created.ResolutionID, "voter-1")

	// Voting is open under a frozen policy and population: the text may not move under the ballots.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/"+created.ResolutionID+"/amend-text",
		domain.AmendTextRequest{Content: "new text", Reason: "typo"}))
	if w.Code != http.StatusConflict || !contains(w.Body.String(), `"code":"controlled_restart_required"`) {
		t.Fatalf("amend while open under a policy: expected 409 controlled_restart_required, got %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/"+created.ResolutionID+"/restart-voting",
		domain.RestartVotingRequest{Reason: "text correction"}))
	if w.Code != http.StatusOK || !hasEvent(pub, "resolution.voting_restarted") {
		t.Fatalf("restart returned %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/"+created.ResolutionID+"/amend-text",
		domain.AmendTextRequest{Content: "new text", Reason: "typo"}))
	if w.Code != http.StatusOK {
		t.Fatalf("amend returned %d %s", w.Code, w.Body.String())
	}
	if !hasEvent(pub, "resolution.text_amended") {
		t.Fatalf("event missing: %v", pub.published)
	}
	s.resolutions[created.ResolutionID].Status = domain.ResolutionStatusPassed
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/"+created.ResolutionID+"/amend-text",
		domain.AmendTextRequest{Content: "again", Reason: "r"}))
	if w.Code != http.StatusConflict {
		t.Fatalf("amend after close: expected 409, got %d", w.Code)
	}
}

func TestCreateResolution_DraftAndMode(t *testing.T) {
	s := newStubStore()
	pub := &stubPublisher{}
	r := newTestRouter(s, pub, &stubAuthz{}, &stubEvidenceReq{})
	body := domain.CreateResolutionRequest{LegalEntityID: "le-001", ResolutionNumber: "R1", Title: "t", Content: "c",
		Category: domain.ResolutionCategoryGovernance, EffectiveFrom: "2026-01-01", Draft: true}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions", body))
	if w.Code != http.StatusCreated || hasEvent(pub, "resolution.proposed") {
		t.Fatalf("a draft must not announce a proposal: %d %v", w.Code, pub.published)
	}
	body.Draft, body.Mode = false, "SHOUTING"
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions", body))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown mode: expected 400, got %d", w.Code)
	}
	body.Mode = ""
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions", body))
	if w.Code != http.StatusCreated || !hasEvent(pub, "resolution.proposed") {
		t.Fatalf("a proposed resolution must publish resolution.proposed: %d %v", w.Code, pub.published)
	}
}

func TestConsent_RejectsUnknownAnswer_AndEvidenceRouteResponds(t *testing.T) {
	s := newStubStore()
	r := newTestRouter(s, &stubPublisher{}, &stubAuthz{}, &stubEvidenceReq{})
	created := createResolution(t, r, "drafter-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, "/v1/resolutions/"+created.ResolutionID+"/consent", map[string]string{"consent": "MAYBE"}))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, "/v1/resolutions/"+created.ResolutionID+"/evidence", nil))
	if w.Code != http.StatusOK || !contains(w.Body.String(), `"authorization_evidence_only":true`) || !contains(w.Body.String(), "UNVERIFIED") {
		t.Fatalf("evidence returned %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodGet, "/v1/resolutions/res-nope/evidence", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func hasEvent(p *stubPublisher, name string) bool {
	for _, e := range p.published {
		if e == name {
			return true
		}
	}
	return false
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
