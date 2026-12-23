package handler_test

// PY-03 (A5): resolving an ambiguous (PENDING_UNKNOWN) submission is an
// operator's assertion of what the provider did. BNK-06 requires the
// evidence it rests on ("provider ID, raw response reference"), BNK-07's
// SoD keeps the person who created the payment from asserting its outcome
// ("same actor should not create payment and manually assert"), and the
// outcome is the spec's own event (PaymentSubmitted /
// PaymentSubmissionRejected), so downstream services learn it.
//
// P1 (ZS-FIN-CTO-002): the assertion is two people's. An independent resolver
// proposes it (202); a second authorized reviewer, neither the creator nor the
// proposer, confirms it (the attempt changes and the event is published) or
// declines it (the attempt stays PENDING_UNKNOWN).

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	authzpkg "zoiko.io/payment-initiation-adapter-svc/internal/authz"
	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/handler"
	"zoiko.io/payment-initiation-adapter-svc/internal/provideradapter"
)

const (
	py03Resolver = "principal-ops-resolver"
	py03Reviewer = "principal-ops-reviewer"
)

func py03Ambiguous(t *testing.T, key string) (http.Handler, *stubStore, *domain.PaymentInitiationAttempt) {
	t.Helper()
	st := newStubStore()
	r := newTestRouter(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq(key, "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatalf("setup: attempt is %s, want PENDING_UNKNOWN", st.attempts[a.AttemptID].Status)
	}
	return r, st, a
}

func py03Body(status domain.AttemptStatus, note, evidence, providerRef string) map[string]any {
	return map[string]any{"ResolvedStatus": status, "Note": note, "EvidenceRef": evidence, "ProviderRef": providerRef}
}

// py03Resolve proposes a resolution.
func py03Resolve(r http.Handler, attemptID, principal string, body map[string]any) (int, string) {
	w := doRequestAs(r, http.MethodPost, "/bnk06/attempts/"+attemptID+"/resolve-ambiguous", body, testTenant, principal)
	return w.Code, w.Body.String()
}

func py03Review(r http.Handler, attemptID, proposalID, verb, principal string, body any) (int, string) {
	w := doRequestAs(r, http.MethodPost, "/bnk06/attempts/"+attemptID+"/resolution-proposals/"+proposalID+"/"+verb, body, testTenant, principal)
	return w.Code, w.Body.String()
}

// py03Propose proposes and returns the proposal, failing unless the answer is want.
func py03Propose(t *testing.T, r http.Handler, attemptID, principal string, body map[string]any, want int) domain.ResolutionProposal {
	t.Helper()
	code, resp := py03Resolve(r, attemptID, principal, body)
	if code != want {
		t.Fatalf("propose: %d %s, want %d", code, resp, want)
	}
	var p domain.ResolutionProposal
	_ = json.Unmarshal([]byte(resp), &p)
	return p
}

func TestPY03_ResolutionRequiresItsEvidence(t *testing.T) {
	long := strings.Repeat("x", 2001)
	for name, body := range map[string]map[string]any{
		"no evidence reference":          py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "", "PRV-123"),
		"blank evidence reference":       py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "   ", "PRV-123"),
		"no reason":                      py03Body(domain.StatusSubmitted, "", "query-provider:result-9", "PRV-123"),
		"submitted without provider ref": py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "query-provider:result-9", ""),
		"reason too long":                py03Body(domain.StatusSubmitted, long, "query-provider:result-9", "PRV-123"),
		"evidence too long":              py03Body(domain.StatusSubmitted, "ok", strings.Repeat("e", 256), "PRV-123"),
		"provider ref too long":          py03Body(domain.StatusSubmitted, "ok", "query-provider:result-9", strings.Repeat("p", 256)),
		"not a resolution status":        py03Body(domain.StatusCancelled, "ok", "query-provider:result-9", ""),
	} {
		r, st, a := py03Ambiguous(t, "idem-py03-"+name)
		if code, body := py03Resolve(r, a.AttemptID, py03Resolver, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, body)
		}
		if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
			t.Errorf("%s: attempt moved to %s", name, st.attempts[a.AttemptID].Status)
		}
	}
}

// The person who created the payment cannot assert its outcome.
func TestPY03_CreatorCannotResolve(t *testing.T) {
	r, st, a := py03Ambiguous(t, "idem-py03-sod")
	code, body := py03Resolve(r, a.AttemptID, a.CreatedByPrincipalID,
		py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "query-provider:result-9", "PRV-123"))
	if code != http.StatusForbidden || !strings.Contains(body, "created") {
		t.Fatalf("creator resolving: %d %s, want 403", code, body)
	}
	if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatalf("attempt moved to %s", st.attempts[a.AttemptID].Status)
	}
}

func TestPY03_AProposalChangesNothingUntilASecondPersonConfirmsIt(t *testing.T) {
	r, st, a := py03Ambiguous(t, "idem-py03-ok")
	p := py03Propose(t, r, a.AttemptID, py03Resolver,
		py03Body(domain.StatusSubmitted, "  provider portal shows it accepted ", " query-provider:result-9 ", " PRV-123 "), http.StatusAccepted)
	if p.Status != domain.ProposalPendingReview || p.EvidenceRef != "query-provider:result-9" || p.ProviderRef != "PRV-123" ||
		p.Note != "provider portal shows it accepted" || p.ProposedByPrincipalID != py03Resolver || len(p.PayloadDigest) != 64 {
		t.Fatalf("proposal %+v; want PENDING_REVIEW with trimmed fields, the proposer and a digest", p)
	}
	if got := st.attempts[a.AttemptID]; got.Status != domain.StatusPendingUnknown || got.ResolvedAt != nil {
		t.Fatalf("a proposal changed the attempt: %s", got.Status)
	}

	// Neither the proposer nor the payment's creator may confirm it.
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", py03Resolver, nil); code != http.StatusForbidden {
		t.Fatalf("the proposer confirms: %d %s, want 403", code, body)
	}
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", a.CreatedByPrincipalID, nil); code != http.StatusForbidden {
		t.Fatalf("the creator confirms: %d %s, want 403", code, body)
	}
	if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatal("a refused confirmation changed the attempt")
	}

	code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", py03Reviewer, nil)
	if code != http.StatusOK {
		t.Fatalf("confirm: %d %s", code, body)
	}
	stored := st.attempts[a.AttemptID]
	if stored.Status != domain.StatusSubmitted || stored.ResolutionEvidenceRef != "query-provider:result-9" ||
		stored.ProviderRequestID != "PRV-123" || stored.ResolvedByPrincipalID != py03Resolver ||
		stored.ResolutionConfirmedByPrincipalID != py03Reviewer || stored.ResolutionProposalID != p.ProposalID ||
		stored.AmbiguousResolutionNote != "provider portal shows it accepted" {
		t.Fatalf("resolved attempt %+v; want SUBMITTED, proposed by the resolver and confirmed by the reviewer", *stored)
	}
	// The same reviewer confirming again gets the result; the decision is final otherwise.
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", py03Reviewer, nil); code != http.StatusOK {
		t.Fatalf("repeat confirm: %d %s, want 200", code, body)
	}
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", "principal-third", nil); code != http.StatusConflict {
		t.Fatalf("another confirmation: %d %s, want 409", code, body)
	}
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "decline", "principal-third", map[string]string{"Reason": "late"}); code != http.StatusConflict {
		t.Fatalf("a decline after confirmation: %d %s, want 409", code, body)
	}
}

// A rejection needs evidence and a reason, not a provider reference.
func TestPY03_ResolvedAsRejected(t *testing.T) {
	r, st, a := py03Ambiguous(t, "idem-py03-rej")
	p := py03Propose(t, r, a.AttemptID, py03Resolver,
		py03Body(domain.StatusRejectedBeforeSubmission, "provider has no record of it", "provider-ticket:4411", ""), http.StatusAccepted)
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", py03Reviewer, nil); code != http.StatusOK {
		t.Fatalf("confirm: %d %s", code, body)
	}
	if s := st.attempts[a.AttemptID]; s.Status != domain.StatusRejectedBeforeSubmission || s.ResolutionEvidenceRef != "provider-ticket:4411" {
		t.Fatalf("resolved attempt %+v", *s)
	}
}

// Inconclusive: the reviewer declines with a reason; the attempt stays PENDING_UNKNOWN and a new proposal can be made.
func TestPY03_ADeclinedProposalLeavesTheAttemptUnknown(t *testing.T) {
	r, st, a := py03Ambiguous(t, "idem-py03-decline")
	p := py03Propose(t, r, a.AttemptID, py03Resolver,
		py03Body(domain.StatusRejectedBeforeSubmission, "no response from the provider", "provider-ticket:1", ""), http.StatusAccepted)
	for name, body := range map[string]any{"no reason": map[string]string{}, "blank reason": map[string]string{"Reason": "  "},
		"reason too long": map[string]string{"Reason": strings.Repeat("r", 2001)}} {
		if code, resp := py03Review(r, a.AttemptID, p.ProposalID, "decline", py03Reviewer, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, resp)
		}
	}
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "decline", py03Resolver, map[string]string{"Reason": "x"}); code != http.StatusForbidden {
		t.Fatalf("the proposer declines: %d %s, want 403", code, body)
	}
	reason := "absence of a response is not proof the payment was not sent"
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "decline", py03Reviewer, map[string]string{"Reason": reason}); code != http.StatusOK {
		t.Fatalf("decline: %d %s", code, body)
	}
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "decline", py03Reviewer, map[string]string{"Reason": reason}); code != http.StatusOK {
		t.Fatalf("repeat decline: %d %s, want 200", code, body)
	}
	if got := st.attempts[a.AttemptID]; got.Status != domain.StatusPendingUnknown || got.ResolvedAt != nil {
		t.Fatalf("a decline changed the attempt: %s", got.Status)
	}
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", "principal-third", nil); code != http.StatusConflict {
		t.Fatalf("confirming a declined proposal: %d %s, want 409", code, body)
	}
	again := py03Propose(t, r, a.AttemptID, py03Resolver,
		py03Body(domain.StatusSubmitted, "bank statement line found", "statement-line:9", "PRV-9"), http.StatusAccepted)
	w := doRequestAs(r, http.MethodGet, "/bnk06/attempts/"+a.AttemptID+"/resolution-proposals", nil, testTenant, py03Reviewer)
	var list []domain.ResolutionProposal
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK || len(list) != 2 ||
		list[0].Status != domain.ProposalDeclined || list[0].ReviewNote != reason || list[1].ProposalID != again.ProposalID {
		t.Fatalf("proposals: %d %s", w.Code, w.Body.String())
	}
}

// The same proposer repeating the same proposal gets it back (200); anything else while one is under review is 409; an
// unknown proposal is 404.
func TestPY03_RepeatedProposalIsIdempotent(t *testing.T) {
	r, _, a := py03Ambiguous(t, "idem-py03-replay")
	same := py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "query-provider:result-9", "PRV-123")
	first := py03Propose(t, r, a.AttemptID, py03Resolver, same, http.StatusAccepted)
	if again := py03Propose(t, r, a.AttemptID, py03Resolver, same, http.StatusOK); again.ProposalID != first.ProposalID {
		t.Fatalf("replay answered %s, want %s", again.ProposalID, first.ProposalID)
	}
	for name, c := range map[string]struct {
		principal string
		body      map[string]any
	}{
		"other evidence": {py03Resolver, py03Body(domain.StatusSubmitted, "x", "query-provider:result-10", "PRV-123")},
		"other outcome":  {py03Resolver, py03Body(domain.StatusRejectedBeforeSubmission, "x", "query-provider:result-9", "")},
		"other provider": {py03Resolver, py03Body(domain.StatusSubmitted, "x", "query-provider:result-9", "PRV-999")},
		"other resolver": {"principal-someone-else", same},
	} {
		if code, body := py03Resolve(r, a.AttemptID, c.principal, c.body); code != http.StatusConflict {
			t.Errorf("%s: %d %s, want 409", name, code, body)
		}
	}
	if code, body := py03Review(r, a.AttemptID, "no-such-proposal", "confirm", py03Reviewer, nil); code != http.StatusNotFound {
		t.Fatalf("unknown proposal: %d %s, want 404", code, body)
	}
	// Once confirmed, the proposer's repeat is still answered; another proposal is a conflict (not PENDING_UNKNOWN).
	if code, body := py03Review(r, a.AttemptID, first.ProposalID, "confirm", py03Reviewer, nil); code != http.StatusOK {
		t.Fatalf("confirm: %d %s", code, body)
	}
	py03Propose(t, r, a.AttemptID, py03Resolver, same, http.StatusOK)
	if code, body := py03Resolve(r, a.AttemptID, py03Resolver, py03Body(domain.StatusRejectedBeforeSubmission, "x", "e", "")); code != http.StatusConflict {
		t.Fatalf("a proposal on a resolved attempt: %d %s, want 409", code, body)
	}
}

// Without the permission, nothing is proposed, confirmed or declined.
func TestPY03_ResolveNeedsThePermission(t *testing.T) {
	st := newStubStore()
	az := &stubAuthz{}
	r := newTestRouter(st, az, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-py03-authz", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	p := py03Propose(t, r, a.AttemptID, py03Resolver, py03Body(domain.StatusSubmitted, "ok", "query-provider:result-9", "PRV-123"), http.StatusAccepted)
	az.deny = true
	if code, body := py03Resolve(r, a.AttemptID, "principal-other",
		py03Body(domain.StatusSubmitted, "ok", "query-provider:result-10", "PRV-123")); code != http.StatusForbidden {
		t.Fatalf("propose: %d %s, want 403", code, body)
	}
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", py03Reviewer, nil); code != http.StatusForbidden {
		t.Fatalf("confirm: %d %s, want 403", code, body)
	}
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "decline", py03Reviewer, map[string]string{"Reason": "x"}); code != http.StatusForbidden {
		t.Fatalf("decline: %d %s, want 403", code, body)
	}
	if w := doRequestAs(r, http.MethodGet, "/bnk06/attempts/"+a.AttemptID+"/resolution-proposals", nil, testTenant, py03Reviewer); w.Code != http.StatusForbidden {
		t.Fatalf("list: %d %s, want 403", w.Code, w.Body.String())
	}
	if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown || st.proposals[a.AttemptID][0].Status != domain.ProposalPendingReview {
		t.Fatal("a denied caller changed something")
	}
}

// Each route checks the spec's BNK-06 permission: proposing and reviewing are payment.attempt.resolve
// (PAYMENT_ATTEMPT_RESOLVE), listing proposals is payment.attempt.read.
func TestPY03_EachRouteChecksItsPermission(t *testing.T) {
	st := newStubStore()
	az := &stubAuthz{}
	r := newTestRouter(st, az, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-py03-actions", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	last := func(step string, want string) {
		t.Helper()
		az.mu.Lock()
		defer az.mu.Unlock()
		if n := len(az.checked); n == 0 || az.checked[n-1] != want {
			t.Fatalf("%s checked %v, want %s last", step, az.checked, want)
		}
		az.checked = nil
	}
	p := py03Propose(t, r, a.AttemptID, py03Resolver, py03Body(domain.StatusSubmitted, "ok", "query-provider:result-9", "PRV-123"), http.StatusAccepted)
	last("propose", handler.PaymentAttemptResolve)
	if w := doRequestAs(r, http.MethodGet, "/bnk06/attempts/"+a.AttemptID+"/resolution-proposals", nil, testTenant, py03Reviewer); w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	last("list", handler.PaymentAttemptRead)
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "decline", py03Reviewer, map[string]string{"Reason": "inconclusive"}); code != http.StatusOK {
		t.Fatalf("decline: %d %s", code, body)
	}
	last("decline", handler.PaymentAttemptResolve)
	p = py03Propose(t, r, a.AttemptID, py03Resolver, py03Body(domain.StatusSubmitted, "ok", "query-provider:result-10", "PRV-123"), http.StatusAccepted)
	az.checked = nil
	if code, body := py03Review(r, a.AttemptID, p.ProposalID, "confirm", py03Reviewer, nil); code != http.StatusOK {
		t.Fatalf("confirm: %d %s", code, body)
	}
	last("confirm", handler.PaymentAttemptResolve)
}

// Failure: when the store or authorization-svc is down, the resolution fails closed (503) and nothing changes; a
// caller with no principal is refused before anything is read (401).
func TestPY03_ResolveFailsClosedWhenADependencyIsDown(t *testing.T) {
	body := py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "query-provider:result-9", "PRV-123")

	r, st, a := py03Ambiguous(t, "idem-py03-store-down")
	st.resolveErr = domain.ErrStoreUnavailable
	if code, resp := py03Resolve(r, a.AttemptID, py03Resolver, body); code != http.StatusServiceUnavailable {
		t.Fatalf("store down: %d %s, want 503", code, resp)
	}
	if got := st.attempts[a.AttemptID]; got.Status != domain.StatusPendingUnknown || got.ResolvedAt != nil {
		t.Fatalf("store down: attempt changed to %s", got.Status)
	}
	// Recovery: once the store is back, the same request is recorded, and confirmed by a second person.
	st.resolveErr = nil
	p := py03Propose(t, r, a.AttemptID, py03Resolver, body, http.StatusAccepted)
	st.resolveErr = domain.ErrStoreUnavailable
	if code, resp := py03Review(r, a.AttemptID, p.ProposalID, "confirm", py03Reviewer, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("store down at confirmation: %d %s, want 503", code, resp)
	}
	if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatal("store down at confirmation: the attempt moved")
	}
	st.resolveErr = nil
	if code, resp := py03Review(r, a.AttemptID, p.ProposalID, "confirm", py03Reviewer, nil); code != http.StatusOK {
		t.Fatalf("after recovery: %d %s, want 200", code, resp)
	}

	st2 := newStubStore()
	az := &stubAuthz{}
	r2 := newTestRouter(st2, az, provideradapter.NewStubProviderAdapter())
	a2 := prepareAttempt(t, r2, newPrepareReq("idem-py03-authz-down", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r2, http.MethodPost, "/bnk06/attempts/"+a2.AttemptID+"/submit", nil, testTenant)
	az.err = authzpkg.ErrAuthzServiceUnavailable
	if code, resp := py03Resolve(r2, a2.AttemptID, py03Resolver, body); code != http.StatusServiceUnavailable {
		t.Fatalf("authorization-svc down: %d %s, want 503", code, resp)
	}
	if st2.attempts[a2.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatal("authorization-svc down: the attempt moved")
	}

	if code, resp := py03Resolve(r2, a2.AttemptID, "", body); code != http.StatusUnauthorized {
		t.Fatalf("no principal: %d %s, want 401", code, resp)
	}
}
