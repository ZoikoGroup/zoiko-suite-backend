package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/retention-registry-svc/internal/domain"
	"zoiko.io/retention-registry-svc/internal/outbox"
)

// --- stub store: targets, receipts, amend (same rules as the real store) ---

func (s *stubStore) AddHoldTarget(_ context.Context, in domain.AddTargetInput, _ string, evts ...outbox.Event) (*domain.HoldTarget, error) {
	h := s.find(in.HoldID, in.CallerTenantID)
	if h == nil {
		return nil, domain.ErrLegalHoldNotFound
	}
	if h.HoldStatus == domain.HoldStatusReleased || h.HoldStatus == domain.HoldStatusVoided {
		return nil, domain.ErrHoldWrongState
	}
	for _, t := range s.targets {
		if t.LegalHoldID == h.LegalHoldID && t.TargetType == in.TargetType && t.TargetRef == in.TargetRef {
			return nil, domain.ErrTargetExists
		}
	}
	t := domain.HoldTarget{TargetID: uuid.NewString(), LegalHoldID: h.LegalHoldID, TargetType: in.TargetType,
		TargetRef: in.TargetRef, CreatedBy: in.Actor, CreatedAt: time.Now().UTC(), State: domain.TargetPending}
	s.targets = append(s.targets, t)
	s.outboxEvents = append(s.outboxEvents, evts...)
	return &t, nil
}

func (s *stubStore) ListHoldTargets(_ context.Context, id, tenant string) (*domain.HoldCoverage, error) {
	h := s.find(id, tenant)
	if h == nil {
		return nil, domain.ErrLegalHoldNotFound
	}
	var ts []domain.HoldTarget
	for _, t := range s.targets {
		if t.LegalHoldID == id {
			t.State = domain.ComputeTargetState(t.ReceiptOutcome, t.ReceiptScopeRevision, h.ScopeRevision)
			ts = append(ts, t)
		}
	}
	c := domain.BuildCoverage(id, h.ScopeRevision, ts)
	return &c, nil
}

func (s *stubStore) RecordTargetReceipt(_ context.Context, in domain.ReceiptInput, _ string, evts ...outbox.Event) (*domain.HoldTarget, error) {
	h := s.find(in.HoldID, in.CallerTenantID)
	if h == nil {
		return nil, domain.ErrLegalHoldNotFound
	}
	if !domain.BlocksDisposal(h.HoldStatus) {
		return nil, domain.ErrHoldWrongState
	}
	if in.ScopeRevision != h.ScopeRevision {
		return nil, domain.ErrReceiptStale
	}
	for i := range s.targets {
		t := &s.targets[i]
		if t.TargetID == in.TargetID && t.LegalHoldID == h.LegalHoldID {
			o, r := in.Outcome, in.ScopeRevision
			t.ReceiptOutcome, t.ReceiptScopeRevision = &o, &r
			t.State = domain.ComputeTargetState(t.ReceiptOutcome, t.ReceiptScopeRevision, h.ScopeRevision)
			s.outboxEvents = append(s.outboxEvents, evts...)
			cp := *t
			return &cp, nil
		}
	}
	return nil, domain.ErrTargetNotFound
}

func (s *stubStore) AmendLegalHold(_ context.Context, in domain.AmendInput, _ string, evts ...outbox.Event) (*domain.LegalHold, error) {
	h := s.find(in.ID, in.CallerTenantID)
	if h == nil {
		return nil, domain.ErrLegalHoldNotFound
	}
	if in.ExpectedRevision != h.Revision {
		return nil, domain.ErrHoldStaleRevision
	}
	if h.HoldStatus != domain.HoldStatusDraft && h.HoldStatus != domain.HoldStatusActive {
		return nil, domain.ErrHoldWrongState
	}
	if in.Reason == "" {
		return nil, domain.ErrHoldReasonRequired
	}
	changed, scope := false, false
	if in.ScopeDescription != nil && *in.ScopeDescription != h.ScopeDescription {
		h.ScopeDescription, changed, scope = *in.ScopeDescription, true, true
	}
	if in.Title != nil {
		v := *in.Title
		h.Title, changed = &v, true
	}
	if !changed {
		return nil, domain.ErrAmendNoChange
	}
	h.Revision++
	if scope {
		h.ScopeRevision++
	}
	s.outboxEvents = append(s.outboxEvents, evts...)
	cp := *h
	return &cp, nil
}

// --- tests ---

func newActive(t *testing.T, r http.Handler) domain.LegalHold {
	t.Helper()
	return decodeHold(t, send(t, r, buildRequest(http.MethodPost, "/v1/legal-holds", domain.CreateLegalHoldRequest{ScopeDescription: "x", Authority: "y"})))
}

func addTarget(t *testing.T, r http.Handler, holdID, ref string) domain.HoldTarget {
	t.Helper()
	w := postAs(t, r, "/v1/legal-holds/"+holdID+"/targets", map[string]any{"target_type": "REPOSITORY", "target_ref": ref}, "records-officer-1")
	if w.Code != http.StatusCreated {
		t.Fatalf("add target: %d %s", w.Code, w.Body.String())
	}
	var tg domain.HoldTarget
	_ = json.Unmarshal(w.Body.Bytes(), &tg)
	return tg
}

func coverageOf(t *testing.T, r http.Handler, holdID string) (domain.HoldCoverage, map[string]any) {
	t.Helper()
	w := send(t, r, buildRequest(http.MethodGet, "/v1/legal-holds/"+holdID+"/targets", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("coverage: %d %s", w.Code, w.Body.String())
	}
	var env struct {
		Coverage           domain.HoldCoverage `json:"coverage"`
		CentralEnforcement map[string]any      `json:"central_enforcement"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return env.Coverage, env.CentralEnforcement
}

func ack(t *testing.T, r http.Handler, holdID, targetID string, scope int) *httptest.ResponseRecorder {
	t.Helper()
	return postAs(t, r, "/v1/legal-holds/"+holdID+"/targets/"+targetID+"/receipt",
		map[string]any{"outcome": "ACK", "scope_revision": scope, "connector_version": "1.2", "protected_version_count": 4}, "connector")
}

func TestCoverage_FourOfFiveIsPartiallyApplied(t *testing.T) {
	h, _, _ := newTestHandler()
	r := newTestRouter(h)
	hold := newActive(t, r)
	var ts []domain.HoldTarget
	for i := 0; i < 5; i++ {
		ts = append(ts, addTarget(t, r, hold.LegalHoldID, "repo-"+strconv.Itoa(i)))
	}
	cov, _ := coverageOf(t, r, hold.LegalHoldID)
	if cov.State != domain.CoveragePartiallyApplied || cov.Pending != 5 {
		t.Fatalf("no receipts yet: %+v", cov)
	}
	for _, tg := range ts[:4] {
		if w := ack(t, r, hold.LegalHoldID, tg.TargetID, 1); w.Code != http.StatusOK {
			t.Fatalf("ack: %d %s", w.Code, w.Body.String())
		}
	}
	cov, ce := coverageOf(t, r, hold.LegalHoldID)
	if cov.State != domain.CoveragePartiallyApplied || cov.Acknowledged != 4 || len(cov.Unresolved) != 1 {
		t.Fatalf("4 of 5 must be PARTIALLY_APPLIED and name the unresolved target: %+v", cov)
	}
	if ce["blocks_disposition"] != true {
		t.Error("central enforcement is reported on its own axis")
	}
	ack(t, r, hold.LegalHoldID, ts[4].TargetID, 1)
	if cov, _ = coverageOf(t, r, hold.LegalHoldID); cov.State != domain.CoverageComplete {
		t.Fatalf("all acknowledged: %+v", cov)
	}
}

func TestCoverage_NoTargetsIsNeverComplete(t *testing.T) {
	h, _, _ := newTestHandler()
	r := newTestRouter(h)
	hold := newActive(t, r)
	if cov, _ := coverageOf(t, r, hold.LegalHoldID); cov.State != domain.CoverageNoTargets {
		t.Fatalf("a hold with no targets must not report complete: %+v", cov)
	}
}

func TestReceipt_Validation(t *testing.T) {
	h, _, _ := newTestHandler()
	r := newTestRouter(h)
	hold := newActive(t, r)
	tg := addTarget(t, r, hold.LegalHoldID, "repo")
	base := "/v1/legal-holds/" + hold.LegalHoldID + "/targets/" + tg.TargetID + "/receipt"
	for name, body := range map[string]map[string]any{
		"no scope revision": {"outcome": "ACK", "connector_version": "1", "protected_version_count": 1},
		"ack no connector":  {"outcome": "ACK", "scope_revision": 1, "protected_version_count": 1},
		"ack no count":      {"outcome": "ACK", "scope_revision": 1, "connector_version": "1"},
		"failed no reason":  {"outcome": "FAILED", "scope_revision": 1},
		"bad outcome":       {"outcome": "DONE", "scope_revision": 1},
	} {
		if w := postAs(t, r, base, body, "connector"); w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", name, w.Code)
		}
	}
}

func TestAmend_StaleReceiptRejectedAndCoverageReopens(t *testing.T) {
	h, _, _ := newTestHandler()
	r := newTestRouter(h)
	hold := newActive(t, r)
	tg := addTarget(t, r, hold.LegalHoldID, "repo")
	ack(t, r, hold.LegalHoldID, tg.TargetID, 1)
	if cov, _ := coverageOf(t, r, hold.LegalHoldID); cov.State != domain.CoverageComplete {
		t.Fatalf("precondition: %+v", cov)
	}

	if w := postAs(t, r, "/v1/legal-holds/"+hold.LegalHoldID+"/amend", map[string]any{"reason": "r", "scope_description": "wider"}, "counsel"); w.Code != http.StatusBadRequest {
		t.Fatalf("amend without expected_revision: expected 400, got %d", w.Code)
	}
	w := postAs(t, r, "/v1/legal-holds/"+hold.LegalHoldID+"/amend",
		map[string]any{"expected_revision": hold.Revision, "reason": "added custodians", "scope_description": "wider"}, "counsel")
	if w.Code != http.StatusOK {
		t.Fatalf("amend: %d %s", w.Code, w.Body.String())
	}
	amended := decodeHold(t, w)
	if amended.ScopeRevision != 2 || amended.HoldStatus != domain.HoldStatusActive || !amended.BlocksDisposition {
		t.Fatalf("amend must bump scope revision and keep protecting: %+v", amended)
	}
	// The old acknowledgement no longer counts.
	cov, _ := coverageOf(t, r, hold.LegalHoldID)
	if cov.State != domain.CoveragePartiallyApplied || cov.Stale != 1 || cov.Acknowledged != 0 {
		t.Fatalf("old ACK must be stale after amend: %+v", cov)
	}
	// Replaying the old-revision receipt is refused.
	if w := ack(t, r, hold.LegalHoldID, tg.TargetID, 1); w.Code != http.StatusConflict {
		t.Fatalf("replayed receipt: expected 409, got %d", w.Code)
	}
	if w := ack(t, r, hold.LegalHoldID, tg.TargetID, 2); w.Code != http.StatusOK {
		t.Fatalf("current receipt: %d", w.Code)
	}
	if cov, _ = coverageOf(t, r, hold.LegalHoldID); cov.State != domain.CoverageComplete {
		t.Fatalf("after a current receipt: %+v", cov)
	}
	// Stale revision on the amend itself.
	if w := postAs(t, r, "/v1/legal-holds/"+hold.LegalHoldID+"/amend",
		map[string]any{"expected_revision": hold.Revision, "reason": "r", "title": "t"}, "counsel"); w.Code != http.StatusConflict {
		t.Fatalf("stale expected_revision: expected 409, got %d", w.Code)
	}
}

func TestAmend_CannotTouchEnforcementScope(t *testing.T) {
	h, _, _ := newTestHandler()
	r := newTestRouter(h)
	hold := newActive(t, r)
	for _, field := range []string{"record_class", "tenant_id", "entity_ref", "hold_status"} {
		w := postAs(t, r, "/v1/legal-holds/"+hold.LegalHoldID+"/amend",
			map[string]any{"expected_revision": hold.Revision, "reason": "r", field: "X"}, "counsel")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: amend must refuse enforcement fields, got %d", field, w.Code)
		}
	}
}

func TestTargets_TenantScopedAndDuplicate(t *testing.T) {
	h, st, _ := newTestHandler()
	r := newTestRouter(h)
	tB := tenantB
	st.holds = append(st.holds, domain.LegalHold{LegalHoldID: uuid.NewString(), TenantID: &tB, HoldStatus: domain.HoldStatusActive, ScopeRevision: 1})
	other := st.holds[len(st.holds)-1].LegalHoldID
	if w := postAs(t, r, "/v1/legal-holds/"+other+"/targets", map[string]any{"target_type": "REPOSITORY", "target_ref": "x"}, "x"); w.Code != http.StatusNotFound {
		t.Errorf("another tenant's hold: expected 404, got %d", w.Code)
	}
	if w := send(t, r, buildRequest(http.MethodGet, "/v1/legal-holds/"+other+"/targets", nil)); w.Code != http.StatusNotFound {
		t.Errorf("another tenant's coverage: expected 404, got %d", w.Code)
	}
	hold := newActive(t, r)
	addTarget(t, r, hold.LegalHoldID, "dup")
	if w := postAs(t, r, "/v1/legal-holds/"+hold.LegalHoldID+"/targets", map[string]any{"target_type": "REPOSITORY", "target_ref": "dup"}, "x"); w.Code != http.StatusConflict {
		t.Errorf("duplicate target: expected 409, got %d", w.Code)
	}
}
