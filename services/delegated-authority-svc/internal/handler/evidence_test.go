package handler_test

// Evidence reads (29 Dec 2026): GET /v1/delegations/{id}/history,
// /v1/delegations/history, /v1/delegations/refusals, /v1/delegations/summary.
// Each is scoped like the register: an entity read needs DELEGATION_VIEW, a
// read without one is the caller's own, and naming someone else is refused.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/delegated-authority-svc/internal/domain"
)

const evGrant = "00000000-0000-4000-8000-0000000000e1"

func seedEvidence(s *stubStore) {
	now := time.Now().UTC()
	s.byID[evGrant] = &domain.DelegationGrant{DelegationID: evGrant, TenantID: "tenant-abc", LegalEntityID: "le-us",
		DelegatorPrincipalID: "cfo-alice", DelegatePrincipalID: "me", ActionType: "PAYMENT_APPROVE", CreatedByPrincipalID: "cfo-alice",
		Status: domain.DelegationStatusActive, EffectiveFrom: now, EffectiveTo: now.Add(24 * time.Hour), CorrelationID: "c-e1",
		CreatedAt: now, Version: 3}
	row := func(id int64, grant, entity, delegator, delegate, transition string, v int64) domain.HistoryEntry {
		return domain.HistoryEntry{HistoryID: id, DelegationID: grant, Version: v, Transition: transition, Status: domain.DelegationStatusActive,
			LegalEntityID: entity, DelegatorPrincipalID: delegator, DelegatePrincipalID: delegate, ActorPrincipalID: delegator,
			ActionType: "PAYMENT_APPROVE", RecordedAt: now}
	}
	s.history = []domain.HistoryEntry{
		row(1, evGrant, "le-us", "cfo-alice", "me", domain.TransitionActivated, 1),
		row(2, evGrant, "le-us", "cfo-alice", "me", domain.TransitionSuspended, 2),
		row(3, evGrant, "le-us", "cfo-alice", "me", domain.TransitionResumed, 3),
		row(4, "00000000-0000-4000-8000-0000000000e2", "le-uk", "bob", "carol", domain.TransitionActivated, 1),
	}
}

func decodeHistory(t *testing.T, rr *httptest.ResponseRecorder) []domain.HistoryEntry {
	t.Helper()
	var out []domain.HistoryEntry
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode history: %v (%s)", err, rr.Body.String())
	}
	return out
}

// One grant's history: every transition, oldest first, for a party; an outsider
// without DELEGATION_VIEW is answered exactly like a missing id.
func TestEvidence_GrantHistoryIsReadLikeTheGrant(t *testing.T) {
	s := newStubStore()
	seedEvidence(s)

	party := doReq(newRouter(s, &stubAuthZ{}, nil), http.MethodGet, "/v1/delegations/"+evGrant+"/history", nil, "me", "")
	if party.Code != http.StatusOK {
		t.Fatalf("party: %d %s", party.Code, party.Body.String())
	}
	got := decodeHistory(t, party)
	if len(got) != 3 || got[0].Transition != domain.TransitionActivated || got[2].Transition != domain.TransitionResumed {
		t.Fatalf("the whole history of this grant, oldest first: %+v", got)
	}
	if party.Header().Get("ETag") == "" {
		t.Fatal("the history answer carries the grant's ETag")
	}

	denied := newScopedAuthZ("outsider|DELEGATION_VIEW")
	out := doReq(newRouterAuthz(s, denied), http.MethodGet, "/v1/delegations/"+evGrant+"/history", nil, "outsider", "")
	if out.Code != http.StatusNotFound {
		t.Fatalf("an outsider without DELEGATION_VIEW must get 404, got %d", out.Code)
	}
	viewer := doReq(newRouterAuthz(s, newScopedAuthZ()), http.MethodGet, "/v1/delegations/"+evGrant+"/history", nil, "auditor", "")
	if viewer.Code != http.StatusOK || len(decodeHistory(t, viewer)) != 3 {
		t.Fatalf("a DELEGATION_VIEW holder reads it: %d %s", viewer.Code, viewer.Body.String())
	}
	missing := doReq(newRouter(s, &stubAuthZ{}, nil), http.MethodGet, "/v1/delegations/"+uuid.NewString()+"/history", nil, "me", "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unknown grant: %d", missing.Code)
	}
}

// The event log: entity scope needs DELEGATION_VIEW; without an entity only
// the caller's own grants' transitions come back.
func TestEvidence_EventLogIsScoped(t *testing.T) {
	s := newStubStore()
	seedEvidence(s)

	refused := doReq(newRouterAuthz(s, newScopedAuthZ("auditor|DELEGATION_VIEW")), http.MethodGet, "/v1/delegations/history?legal_entity_id=le-uk", nil, "auditor", "")
	if refused.Code != http.StatusForbidden {
		t.Fatalf("entity log without DELEGATION_VIEW: %d", refused.Code)
	}
	entity := doReq(newRouterAuthz(s, newScopedAuthZ()), http.MethodGet, "/v1/delegations/history?legal_entity_id=le-uk", nil, "auditor", "")
	if got := decodeHistory(t, entity); entity.Code != http.StatusOK || len(got) != 1 || got[0].LegalEntityID != "le-uk" {
		t.Fatalf("entity log lists that entity only: %d %+v", entity.Code, got)
	}

	self := doReq(newRouter(s, &stubAuthZ{}, nil), http.MethodGet, "/v1/delegations/history", nil, "me", "")
	got := decodeHistory(t, self)
	if self.Code != http.StatusOK || len(got) != 3 {
		t.Fatalf("self log lists the caller's own grants only: %d %+v", self.Code, got)
	}
	if got[0].HistoryID < got[len(got)-1].HistoryID {
		t.Fatalf("the log is newest first: %+v", got)
	}
	if last := s.historyAsked[len(s.historyAsked)-1]; last.SelfPrincipalID != "me" || last.LegalEntityID != "" {
		t.Fatalf("an unscoped read must be narrowed to the caller in the store: %+v", last)
	}

	only := doReq(newRouter(s, &stubAuthZ{}, nil), http.MethodGet, "/v1/delegations/history?transition=suspended", nil, "me", "")
	if got := decodeHistory(t, only); len(got) != 1 || got[0].Transition != domain.TransitionSuspended {
		t.Fatalf("?transition narrows the log: %+v", got)
	}
}

func TestEvidence_EventLogRefusesBadFiltersAndPagesByCursor(t *testing.T) {
	s := newStubStore()
	seedEvidence(s)
	r := newRouter(s, &stubAuthZ{}, nil)
	for _, q := range []string{"transition=DELETED", "offset=1", "cursor=not-a-cursor", "limit=0", "limit=501"} {
		if rr := doReq(r, http.MethodGet, "/v1/delegations/history?"+q, nil, "me", ""); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s must be 400, got %d", q, rr.Code)
		}
	}

	first := doReq(r, http.MethodGet, "/v1/delegations/history?limit=2", nil, "me", "")
	page1 := decodeHistory(t, first)
	next := first.Header().Get("X-Next-Cursor")
	if len(page1) != 2 || next == "" {
		t.Fatalf("a full page carries the next cursor: %d rows, %q", len(page1), next)
	}
	second := doReq(r, http.MethodGet, "/v1/delegations/history?limit=2&cursor="+next, nil, "me", "")
	page2 := decodeHistory(t, second)
	if len(page2) != 1 || page2[0].HistoryID >= page1[1].HistoryID || second.Header().Get("X-Next-Cursor") != "" {
		t.Fatalf("the second page continues after the first and ends the log: %+v next=%q", page2, second.Header().Get("X-Next-Cursor"))
	}
}

func decodeRefusals(t *testing.T, rr *httptest.ResponseRecorder) []domain.RefusedEscalation {
	t.Helper()
	var out []domain.RefusedEscalation
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode refusals: %v (%s)", err, rr.Body.String())
	}
	return out
}

// A refused attempt is readable as evidence: on its entity by a DELEGATION_VIEW
// holder, and by the person who tried and the delegator it named.
func TestEvidence_RefusalsAreReadableEvidence(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, nil)
	now := time.Now().UTC()
	body := delegationBody("legal", uuid.NewString(), now, now.Add(24*time.Hour))
	body["delegate_principal_id"] = "admin" // routing someone else's authority to yourself
	if rr := doReq(r, http.MethodPost, "/v1/delegations/", body, "admin", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("self-dealing must be refused: %d %s", rr.Code, rr.Body.String())
	}

	entity := doReq(r, http.MethodGet, "/v1/delegations/refusals?legal_entity_id=le-us", nil, "auditor", "")
	got := decodeRefusals(t, entity)
	if entity.Code != http.StatusOK || len(got) != 1 || got[0].RefusalReason != "self_dealing" || got[0].CallerPrincipalID != "admin" {
		t.Fatalf("the entity's refusals list the attempt: %d %+v", entity.Code, got)
	}
	for _, who := range []string{"admin", "legal"} {
		if rr := doReq(r, http.MethodGet, "/v1/delegations/refusals", nil, who, ""); len(decodeRefusals(t, rr)) != 1 {
			t.Fatalf("%s sees the refusal in their own scope", who)
		}
	}
	if rr := doReq(r, http.MethodGet, "/v1/delegations/refusals", nil, "bystander", ""); len(decodeRefusals(t, rr)) != 0 {
		t.Fatal("a bystander's own scope holds nobody else's refusals")
	}
	if rr := doReq(r, http.MethodGet, "/v1/delegations/refusals?caller_principal_id=admin", nil, "bystander", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("naming another caller without an entity is refused, got %d", rr.Code)
	}
	if rr := doReq(r, http.MethodGet, "/v1/delegations/refusals?refusal_reason=bribery", nil, "admin", ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("an unknown reason is 400, got %d", rr.Code)
	}
	if rr := doReq(r, http.MethodGet, "/v1/delegations/refusals?refusal_reason=sod_conflict&legal_entity_id=le-us", nil, "auditor", ""); len(decodeRefusals(t, rr)) != 0 {
		t.Fatal("?refusal_reason narrows the list")
	}
	denied := doReq(newRouterAuthz(s, newScopedAuthZ("auditor|DELEGATION_VIEW")), http.MethodGet, "/v1/delegations/refusals?legal_entity_id=le-us", nil, "auditor", "")
	if denied.Code != http.StatusForbidden {
		t.Fatalf("entity refusals without DELEGATION_VIEW: %d", denied.Code)
	}
}

func TestEvidence_SummaryIsScoped(t *testing.T) {
	s := newStubStore()
	seedEvidence(s)
	r := newRouter(s, &stubAuthZ{}, nil)

	self := doReq(r, http.MethodGet, "/v1/delegations/summary", nil, "me", "")
	var sum domain.DelegationSummary
	if err := json.Unmarshal(self.Body.Bytes(), &sum); err != nil || self.Code != http.StatusOK {
		t.Fatalf("self summary: %d %s", self.Code, self.Body.String())
	}
	if sum.Scope != "self" || sum.Total != 1 || sum.ExpiringWithinDays != 7 {
		t.Fatalf("self summary counts the caller's own grants with a 7-day horizon: %+v", sum)
	}
	if rr := doReq(r, http.MethodGet, "/v1/delegations/summary?legal_entity_id=le-us&expiring_within_days=30", nil, "auditor", ""); rr.Code != http.StatusOK {
		t.Fatalf("entity summary: %d", rr.Code)
	} else if f := s.summaryAsked[len(s.summaryAsked)-1]; f.LegalEntityID != "le-us" || f.SelfPrincipalID != "" || f.ExpiringWithin != 30*24*time.Hour {
		t.Fatalf("entity summary reaches the store unnarrowed with the horizon: %+v", f)
	}
	for _, q := range []string{"expiring_within_days=0", "expiring_within_days=91", "expiring_within_days=x"} {
		if rr := doReq(r, http.MethodGet, "/v1/delegations/summary?"+q, nil, "me", ""); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s must be 400, got %d", q, rr.Code)
		}
	}
	denied := doReq(newRouterAuthz(s, newScopedAuthZ("auditor|DELEGATION_VIEW")), http.MethodGet, "/v1/delegations/summary?legal_entity_id=le-us", nil, "auditor", "")
	if denied.Code != http.StatusForbidden {
		t.Fatalf("entity summary without DELEGATION_VIEW: %d", denied.Code)
	}
	if rr := doReq(r, http.MethodGet, "/v1/iam/delegations/summary", nil, "me", ""); rr.Code != http.StatusOK {
		t.Fatalf("the IAM alias serves the summary too: %d", rr.Code)
	}
}
