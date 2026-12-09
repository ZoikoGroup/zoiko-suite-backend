package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zoiko.io/retention-registry-svc/internal/domain"
	"zoiko.io/retention-registry-svc/internal/outbox"
)

// --- stub store: lifecycle (mirrors the rules the real store enforces under lock) ---

func (s *stubStore) find(id, tenant string) *domain.LegalHold {
	for i := range s.holds {
		if s.holds[i].LegalHoldID == id && visibleTo(s.holds[i].TenantID, tenant) {
			return &s.holds[i]
		}
	}
	return nil
}

func (s *stubStore) TransitionLegalHold(_ context.Context, in domain.TransitionInput, _ string, evts ...outbox.Event) (*domain.LegalHold, error) {
	h := s.find(in.ID, in.CallerTenantID)
	if h == nil {
		return nil, domain.ErrLegalHoldNotFound
	}
	if in.ExpectedRevision != nil && *in.ExpectedRevision != h.Revision {
		return nil, domain.ErrHoldStaleRevision
	}
	now := time.Now().UTC()
	actor := in.Actor
	switch in.Command {
	case domain.CmdSubmit:
		if h.HoldStatus != domain.HoldStatusDraft {
			return nil, domain.ErrHoldWrongState
		}
		h.HoldStatus, h.SubmittedByPrincipalID = domain.HoldStatusApprovalPending, &actor
	case domain.CmdApprove:
		if h.HoldStatus != domain.HoldStatusApprovalPending {
			return nil, domain.ErrHoldWrongState
		}
		if actor == h.CreatedByPrincipalID || (h.SubmittedByPrincipalID != nil && actor == *h.SubmittedByPrincipalID) {
			return nil, domain.ErrHoldSelfDecision
		}
		h.HoldStatus, h.ApprovedByPrincipalID, h.ActivatedAt = domain.HoldStatusActive, &actor, &now
	case domain.CmdVoid:
		if in.Reason == "" {
			return nil, domain.ErrHoldReasonRequired
		}
		if h.HoldStatus != domain.HoldStatusDraft && h.HoldStatus != domain.HoldStatusApprovalPending {
			return nil, domain.ErrHoldWrongState
		}
		h.HoldStatus = domain.HoldStatusVoided
	case domain.CmdRequestRelease:
		if in.Reason == "" {
			return nil, domain.ErrHoldReasonRequired
		}
		if h.HoldStatus != domain.HoldStatusActive {
			return nil, domain.ErrHoldWrongState
		}
		h.HoldStatus, h.ReleaseRequestedByPrincipalID = domain.HoldStatusReleasePending, &actor
	case domain.CmdRejectRelease:
		if h.HoldStatus != domain.HoldStatusReleasePending {
			return nil, domain.ErrHoldWrongState
		}
		h.HoldStatus, h.ReleaseRequestedByPrincipalID = domain.HoldStatusActive, nil
	}
	h.Revision++
	s.outboxEvents = append(s.outboxEvents, evts...)
	h.Decorate(now)
	cp := *h
	return &cp, nil
}

func (s *stubStore) ReviewLegalHold(_ context.Context, in domain.ReviewInput, _ string, evts ...outbox.Event) (*domain.LegalHold, error) {
	h := s.find(in.ID, in.CallerTenantID)
	if h == nil {
		return nil, domain.ErrLegalHoldNotFound
	}
	if in.ExpectedRevision != nil && *in.ExpectedRevision != h.Revision {
		return nil, domain.ErrHoldStaleRevision
	}
	if !domain.BlocksDisposal(h.HoldStatus) {
		return nil, domain.ErrHoldWrongState
	}
	now := time.Now().UTC()
	h.LastReviewedAt, h.NextReviewAt = &now, in.NextReviewAt
	h.Revision++
	s.outboxEvents = append(s.outboxEvents, evts...)
	h.Decorate(now)
	cp := *h
	return &cp, nil
}

func (s *stubStore) ListHoldEvents(_ context.Context, id, tenant string) ([]domain.HoldEvent, error) {
	if s.find(id, tenant) == nil {
		return nil, domain.ErrLegalHoldNotFound
	}
	return []domain.HoldEvent{}, nil
}

func (s *stubStore) SummariseHolds(_ context.Context, tenant string, now time.Time) (*domain.HoldSummary, error) {
	sum := &domain.HoldSummary{AsOf: now}
	for i := range s.holds {
		h := s.holds[i]
		if !visibleTo(h.TenantID, tenant) {
			continue
		}
		h.Decorate(now)
		switch h.HoldStatus {
		case domain.HoldStatusActive:
			sum.Active++
		case domain.HoldStatusReleasePending:
			sum.ReleasePending++
		case domain.HoldStatusDraft:
			sum.Draft++
		case domain.HoldStatusApprovalPending:
			sum.ApprovalPending++
		}
		switch h.ReviewState {
		case domain.ReviewOverdue:
			sum.ReviewOverdue++
		case domain.ReviewDueSoon:
			sum.ReviewDueSoon++
		case domain.ReviewNotScheduled:
			sum.NoReviewScheduled++
		}
	}
	return sum, nil
}

// --- helpers ---

func asPrincipal(method, path string, body any, principal string) *http.Request {
	r := buildRequest(method, path, body)
	r.Header.Set("X-Principal-Id", principal)
	return r
}

func send(t *testing.T, r http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func decodeHold(t *testing.T, w *httptest.ResponseRecorder) domain.LegalHold {
	t.Helper()
	var h domain.LegalHold
	if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
		t.Fatalf("decode hold: %v — %s", err, w.Body.String())
	}
	return h
}

func createDraft(t *testing.T, r http.Handler, maker string) domain.LegalHold {
	t.Helper()
	w := send(t, r, asPrincipal(http.MethodPost, "/v1/legal-holds", domain.CreateLegalHoldRequest{
		ScopeDescription: "matter", Authority: "Counsel", AsDraft: true, MatterRef: "M-1", ReviewCadenceDays: intp(90),
	}, maker))
	if w.Code != http.StatusCreated {
		t.Fatalf("create draft: %d %s", w.Code, w.Body.String())
	}
	return decodeHold(t, w)
}

func intp(n int) *int { return &n }

func postAs(t *testing.T, r http.Handler, path string, body any, principal string) *httptest.ResponseRecorder {
	t.Helper()
	return send(t, r, asPrincipal(http.MethodPost, path, body, principal))
}

// --- tests ---

func TestCreateLegalHold_DefaultIsStillActiveAndEngaged(t *testing.T) {
	h, st, _ := newTestHandler()
	r := newTestRouter(h)
	w := send(t, r, buildRequest(http.MethodPost, "/v1/legal-holds", domain.CreateLegalHoldRequest{
		ScopeDescription: "urgent", Authority: "Counsel", ReviewCadenceDays: intp(30),
	}))
	got := decodeHold(t, w)
	if got.HoldStatus != domain.HoldStatusActive || !got.BlocksDisposition || got.ActivatedAt == nil {
		t.Fatalf("a hold created the usual way must be ACTIVE and protecting at once, got %+v", got)
	}
	if got.NextReviewAt == nil {
		t.Error("a review cadence should schedule the first review")
	}
	if len(st.outboxEvents) != 1 || st.outboxEvents[0].EventType != "legal_hold.engaged" {
		t.Errorf("expected legal_hold.engaged, got %+v", st.outboxEvents)
	}
}

func TestDraftHold_ProtectsNothingAndAnnouncesNoHold(t *testing.T) {
	h, st, _ := newTestHandler()
	r := newTestRouter(h)
	draft := createDraft(t, r, "maker")
	if draft.HoldStatus != domain.HoldStatusDraft || draft.BlocksDisposition {
		t.Fatalf("a draft must not block disposal, got %+v", draft)
	}
	for _, e := range st.outboxEvents {
		if e.EventType == "legal_hold.engaged" {
			t.Fatal("a draft must not emit legal_hold.engaged: consumers would act on a hold that protects nothing")
		}
	}
	w := send(t, r, buildRequest(http.MethodGet, "/v1/retention/resolve?record_class=ANY", nil))
	var res domain.RetentionResolution
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Blocked {
		t.Fatal("resolve must not report a draft as a block")
	}
}

func TestHoldLifecycle_SubmitApproveByDifferentPrincipal(t *testing.T) {
	h, st, _ := newTestHandler()
	r := newTestRouter(h)
	d := createDraft(t, r, "maker")
	base := "/v1/legal-holds/" + d.LegalHoldID

	if w := postAs(t, r, base+"/approve", nil, "approver"); w.Code != http.StatusConflict {
		t.Fatalf("approving a draft that was never submitted: expected 409, got %d", w.Code)
	}
	if w := postAs(t, r, base+"/submit", nil, "maker"); w.Code != http.StatusOK {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	if w := postAs(t, r, base+"/approve", nil, "maker"); w.Code != http.StatusForbidden {
		t.Fatalf("the maker approving their own hold: expected 403, got %d", w.Code)
	}
	w := postAs(t, r, base+"/approve", nil, "approver")
	if w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	got := decodeHold(t, w)
	if got.HoldStatus != domain.HoldStatusActive || !got.BlocksDisposition {
		t.Fatalf("approval should activate: %+v", got)
	}
	last := st.outboxEvents[len(st.outboxEvents)-1]
	if last.EventType != "legal_hold.engaged" {
		t.Errorf("activation should announce the hold, got %s", last.EventType)
	}
}

func TestHoldLifecycle_StaleRevisionAndVoidRules(t *testing.T) {
	h, _, _ := newTestHandler()
	r := newTestRouter(h)
	d := createDraft(t, r, "maker")
	base := "/v1/legal-holds/" + d.LegalHoldID

	stale := d.Revision + 5
	if w := postAs(t, r, base+"/submit", map[string]any{"expected_revision": stale}, "maker"); w.Code != http.StatusConflict {
		t.Fatalf("stale revision: expected 409, got %d", w.Code)
	}
	if w := postAs(t, r, base+"/void", nil, "maker"); w.Code != http.StatusBadRequest {
		t.Fatalf("void without a reason: expected 400, got %d", w.Code)
	}
	if w := postAs(t, r, base+"/void", map[string]any{"reason": "raised in error"}, "maker"); w.Code != http.StatusOK {
		t.Fatalf("void: %d", w.Code)
	}

	// A protecting hold can never be voided.
	w := send(t, r, buildRequest(http.MethodPost, "/v1/legal-holds", domain.CreateLegalHoldRequest{ScopeDescription: "x", Authority: "y"}))
	live := decodeHold(t, w)
	if w := postAs(t, r, "/v1/legal-holds/"+live.LegalHoldID+"/void", map[string]any{"reason": "oops"}, "maker"); w.Code != http.StatusConflict {
		t.Fatalf("voiding an ACTIVE hold must be refused, got %d", w.Code)
	}
}

func TestHoldLifecycle_ReleaseRequestStillBlocksUntilReleasedByAnotherPrincipal(t *testing.T) {
	h, _, _ := newTestHandler()
	r := newTestRouter(h)
	live := decodeHold(t, send(t, r, buildRequest(http.MethodPost, "/v1/legal-holds", domain.CreateLegalHoldRequest{ScopeDescription: "x", Authority: "y"})))
	base := "/v1/legal-holds/" + live.LegalHoldID

	if w := postAs(t, r, base+"/release-request", nil, "counsel"); w.Code != http.StatusBadRequest {
		t.Fatalf("release request without a reason: expected 400, got %d", w.Code)
	}
	w := postAs(t, r, base+"/release-request", map[string]any{"reason": "matter settled"}, "counsel")
	if w.Code != http.StatusOK {
		t.Fatalf("release request: %d %s", w.Code, w.Body.String())
	}
	pending := decodeHold(t, w)
	if pending.HoldStatus != domain.HoldStatusReleasePending || !pending.BlocksDisposition {
		t.Fatalf("a requested release must keep protecting: %+v", pending)
	}
	res := send(t, r, buildRequest(http.MethodGet, "/v1/retention/resolve?record_class=ANY", nil))
	var rr domain.RetentionResolution
	_ = json.Unmarshal(res.Body.Bytes(), &rr)
	if !rr.Blocked {
		t.Fatal("resolve must still report RELEASE_PENDING as blocked")
	}

	// The requester cannot make the release, and cannot name themselves as approver.
	if w := postAs(t, r, base+"/release", domain.ReleaseLegalHoldRequest{ReleaseApprovedByPrincipalID: "gc"}, "counsel"); w.Code != http.StatusForbidden {
		t.Fatalf("requester releasing: expected 403, got %d — %s", w.Code, w.Body.String())
	}
	if w := postAs(t, r, base+"/release", domain.ReleaseLegalHoldRequest{ReleaseApprovedByPrincipalID: "counsel"}, "gc"); w.Code != http.StatusForbidden {
		t.Fatalf("requester as approver: expected 403, got %d — %s", w.Code, w.Body.String())
	}
	if w := postAs(t, r, base+"/release", domain.ReleaseLegalHoldRequest{ReleaseApprovedByPrincipalID: "gc"}, "other-counsel"); w.Code != http.StatusOK {
		t.Fatalf("release by others: expected 200, got %d — %s", w.Code, w.Body.String())
	}
}

func TestHoldLifecycle_ReleaseRejectedReturnsToActive(t *testing.T) {
	h, _, _ := newTestHandler()
	r := newTestRouter(h)
	live := decodeHold(t, send(t, r, buildRequest(http.MethodPost, "/v1/legal-holds", domain.CreateLegalHoldRequest{ScopeDescription: "x", Authority: "y"})))
	base := "/v1/legal-holds/" + live.LegalHoldID
	postAs(t, r, base+"/release-request", map[string]any{"reason": "r"}, "counsel")
	w := postAs(t, r, base+"/release-reject", map[string]any{"reason": "still needed"}, "gc")
	if got := decodeHold(t, w); w.Code != http.StatusOK || got.HoldStatus != domain.HoldStatusActive {
		t.Fatalf("reject should return to ACTIVE: %d %+v", w.Code, got)
	}
}

func TestReview_RecordsAndNeverChangesProtection(t *testing.T) {
	h, st, _ := newTestHandler()
	r := newTestRouter(h)
	live := decodeHold(t, send(t, r, buildRequest(http.MethodPost, "/v1/legal-holds", domain.CreateLegalHoldRequest{ScopeDescription: "x", Authority: "y"})))
	base := "/v1/legal-holds/" + live.LegalHoldID + "/review"

	for name, body := range map[string]map[string]any{
		"bad outcome": {"outcome": "DELETE_IT", "note": "n"},
		"no note":     {"outcome": "CONFIRM", "note": "  "},
		"past date":   {"outcome": "CONFIRM", "note": "n", "next_review_at": time.Now().Add(-time.Hour).Format(time.RFC3339)},
		"bad date":    {"outcome": "CONFIRM", "note": "n", "next_review_at": "tomorrow"},
	} {
		if w := postAs(t, r, base, body, "counsel"); w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", name, w.Code)
		}
	}
	next := time.Now().Add(60 * 24 * time.Hour).Format(time.RFC3339)
	w := postAs(t, r, base, map[string]any{"outcome": "EXTEND", "note": "ongoing", "next_review_at": next}, "counsel")
	if w.Code != http.StatusOK {
		t.Fatalf("review: %d %s", w.Code, w.Body.String())
	}
	got := decodeHold(t, w)
	if got.HoldStatus != domain.HoldStatusActive || !got.BlocksDisposition || got.LastReviewedAt == nil {
		t.Fatalf("a review must record itself and leave protection alone: %+v", got)
	}
	if got.ReviewState != domain.ReviewScheduled {
		t.Errorf("review_state = %q, want SCHEDULED", got.ReviewState)
	}
	// A draft cannot be reviewed: there is nothing protecting to review.
	d := createDraft(t, r, "maker")
	if w := postAs(t, r, "/v1/legal-holds/"+d.LegalHoldID+"/review", map[string]any{"outcome": "CONFIRM", "note": "n"}, "counsel"); w.Code != http.StatusConflict {
		t.Errorf("reviewing a draft: expected 409, got %d", w.Code)
	}
	_ = st
}

func TestOverdueReview_DoesNotLiftProtection(t *testing.T) {
	h, st, _ := newTestHandler()
	r := newTestRouter(h)
	tn := tenantA
	past := time.Now().Add(-48 * time.Hour)
	st.holds = append(st.holds, domain.LegalHold{LegalHoldID: "hold-overdue", TenantID: &tn, HoldStatus: domain.HoldStatusActive, NextReviewAt: &past})
	w := send(t, r, buildRequest(http.MethodGet, "/v1/legal-holds/hold-overdue", nil))
	_ = w
	hld := st.find("hold-overdue", tenantA)
	hld.Decorate(time.Now())
	if hld.ReviewState != domain.ReviewOverdue || !hld.BlocksDisposition {
		t.Fatalf("overdue review must still block: %+v", hld)
	}
	res := send(t, r, buildRequest(http.MethodGet, "/v1/retention/resolve?record_class=ANY", nil))
	var rr domain.RetentionResolution
	_ = json.Unmarshal(res.Body.Bytes(), &rr)
	if !rr.Blocked {
		t.Fatal("an overdue review must not stop resolve reporting the hold")
	}
}

func TestSummary_CountsEachAxisSeparatelyAndIsTenantScoped(t *testing.T) {
	h, st, _ := newTestHandler()
	r := newTestRouter(h)
	tA, tB := tenantA, tenantB
	soon, late := time.Now().Add(3*24*time.Hour), time.Now().Add(-24*time.Hour)
	st.holds = append(st.holds,
		domain.LegalHold{LegalHoldID: "a1", TenantID: &tA, HoldStatus: domain.HoldStatusActive, NextReviewAt: &soon},
		domain.LegalHold{LegalHoldID: "a2", TenantID: &tA, HoldStatus: domain.HoldStatusActive, NextReviewAt: &late},
		domain.LegalHold{LegalHoldID: "a3", TenantID: &tA, HoldStatus: domain.HoldStatusReleasePending},
		domain.LegalHold{LegalHoldID: "a4", TenantID: &tA, HoldStatus: domain.HoldStatusDraft},
		domain.LegalHold{LegalHoldID: "b1", TenantID: &tB, HoldStatus: domain.HoldStatusActive},
	)
	w := send(t, r, buildRequest(http.MethodGet, "/v1/legal-holds/summary", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("summary: %d %s", w.Code, w.Body.String())
	}
	var s domain.HoldSummary
	_ = json.Unmarshal(w.Body.Bytes(), &s)
	if s.Active != 2 || s.ReleasePending != 1 || s.Draft != 1 || s.ReviewDueSoon != 1 || s.ReviewOverdue != 1 || s.NoReviewScheduled != 1 {
		t.Fatalf("summary wrong (tenant B's hold must not count): %+v", s)
	}
	if send(t, r, buildRequestAs(http.MethodGet, "/v1/legal-holds/summary", nil, "")).Code != http.StatusUnauthorized {
		t.Error("no tenant scope: expected 401")
	}
}

func TestHoldCommands_AreTenantScoped(t *testing.T) {
	h, st, _ := newTestHandler()
	r := newTestRouter(h)
	tB := tenantB
	st.holds = append(st.holds, domain.LegalHold{LegalHoldID: "b-draft", TenantID: &tB, HoldStatus: domain.HoldStatusDraft})
	for _, p := range []string{"/submit", "/approve", "/void", "/release-request", "/release-reject", "/review"} {
		if w := send(t, r, asPrincipal(http.MethodPost, "/v1/legal-holds/b-draft"+p, map[string]any{"outcome": "CONFIRM", "note": "n"}, "x")); w.Code != http.StatusNotFound {
			t.Errorf("%s on another tenant's hold: expected 404, got %d", p, w.Code)
		}
	}
	if w := send(t, r, buildRequest(http.MethodGet, "/v1/legal-holds/b-draft/events", nil)); w.Code != http.StatusNotFound {
		t.Errorf("events of another tenant's hold: expected 404, got %d", w.Code)
	}
}
