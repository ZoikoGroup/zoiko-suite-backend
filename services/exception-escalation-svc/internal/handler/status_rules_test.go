package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zoiko.io/exception-escalation-svc/internal/domain"
)

// The status route used to accept any move from any status (CLOSED back to
// OPEN), answer a stale expected_version with 500, and leave separation of
// duties to the console. Each is the service's to enforce (3 Dec 2026).

func seedCase(st *mockStore, id string, status domain.CaseStatus, raiser string) {
	now := time.Now().UTC()
	st.cases[id] = &domain.ExceptionCase{
		ExceptionCaseID: id, TenantID: "tenant-001", LegalEntityID: "entity-001",
		ExceptionType: "MISSED_DEADLINE", SeverityLevel: "HIGH", LinkedObjectType: "FILING",
		LinkedObjectID: "ftrk-1", CaseStatus: status, CreatedAt: now,
		CreatedByPrincipalID: raiser, UpdatedAt: now, Version: 3,
	}
}

func moveStatus(t *testing.T, h http.Handler, id, to string, version int, actor string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"case_status": to, "expected_version": version})
	req := httptest.NewRequest("POST", "/v1/exceptions/"+id+"/status", bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", actor)
	req.Header.Set("X-Tenant-Id", "tenant-001")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestStatusStaleVersionIs409(t *testing.T) {
	r, st := setupTestRouter()
	seedCase(st, "c-stale", domain.CaseStatusOpen, "raiser")
	if w := moveStatus(t, r, "c-stale", "INVESTIGATING", 1, "someone-else"); w.Code != http.StatusConflict {
		t.Fatalf("stale expected_version: HTTP %d, want 409", w.Code)
	}
}

func TestStatusIllegalTransitionIs409(t *testing.T) {
	r, st := setupTestRouter()
	seedCase(st, "c-closed", domain.CaseStatusClosed, "raiser")
	if w := moveStatus(t, r, "c-closed", "OPEN", 3, "someone-else"); w.Code != http.StatusConflict {
		t.Fatalf("CLOSED -> OPEN: HTTP %d, want 409", w.Code)
	}
	seedCase(st, "c-open", domain.CaseStatusOpen, "raiser")
	if w := moveStatus(t, r, "c-open", "CLOSED", 3, "someone-else"); w.Code != http.StatusConflict {
		t.Fatalf("OPEN -> CLOSED (not resolved first): HTTP %d, want 409", w.Code)
	}
}

func TestRaiserCannotResolveOrClose(t *testing.T) {
	r, st := setupTestRouter()
	seedCase(st, "c-own", domain.CaseStatusInvestigating, "raiser")
	if w := moveStatus(t, r, "c-own", "RESOLVED", 3, "raiser"); w.Code != http.StatusForbidden {
		t.Fatalf("raiser resolving own case: HTTP %d, want 403", w.Code)
	}
	if w := moveStatus(t, r, "c-own", "RESOLVED", 3, "someone-else"); w.Code != http.StatusOK {
		t.Fatalf("another person resolving: HTTP %d, want 200", w.Code)
	}
	if w := moveStatus(t, r, "c-own", "CLOSED", 4, "raiser"); w.Code != http.StatusForbidden {
		t.Fatalf("raiser closing own case: HTTP %d, want 403", w.Code)
	}
	// The raiser may still work it: investigating and escalating are theirs to do.
	seedCase(st, "c-work", domain.CaseStatusOpen, "raiser")
	if w := moveStatus(t, r, "c-work", "INVESTIGATING", 3, "raiser"); w.Code != http.StatusOK {
		t.Fatalf("raiser investigating own case: HTTP %d, want 200", w.Code)
	}
}

func TestCanTransition(t *testing.T) {
	ok := map[[2]domain.CaseStatus]bool{
		{domain.CaseStatusOpen, domain.CaseStatusInvestigating}:      true,
		{domain.CaseStatusOpen, domain.CaseStatusEscalated}:          true,
		{domain.CaseStatusOpen, domain.CaseStatusResolved}:           true,
		{domain.CaseStatusInvestigating, domain.CaseStatusEscalated}: true,
		{domain.CaseStatusInvestigating, domain.CaseStatusResolved}:  true,
		{domain.CaseStatusEscalated, domain.CaseStatusInvestigating}: true,
		{domain.CaseStatusEscalated, domain.CaseStatusResolved}:      true,
		{domain.CaseStatusResolved, domain.CaseStatusClosed}:         true,
	}
	all := []domain.CaseStatus{domain.CaseStatusOpen, domain.CaseStatusInvestigating, domain.CaseStatusEscalated, domain.CaseStatusResolved, domain.CaseStatusClosed}
	for _, from := range all {
		for _, to := range all {
			if got := domain.CanTransition(from, to); got != ok[[2]domain.CaseStatus{from, to}] {
				t.Errorf("CanTransition(%s, %s) = %v", from, to, got)
			}
		}
	}
}
