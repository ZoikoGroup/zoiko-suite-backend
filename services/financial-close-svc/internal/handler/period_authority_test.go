package handler_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/financial-close-svc/internal/domain"
)

func decodeInto(t *testing.T, raw []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

// REF-05 phase 3 (PERIOD_SERVICE_MIRROR=authoritative): every close step is commanded in
// accounting-period-svc first, and the local transition happens only if REF-05 accepted it.

func authorityEnv(t *testing.T, ref05State string) *mirrorEnv {
	t.Helper()
	return newMirrorEnv(t, mirrorOpts{authoritative: true, ref05State: ref05State})
}

// reviewPeriod is a period in CLOSE_REVIEW, soft-closed and reviewed by preparer-1, with the
// readiness gates already satisfied so these tests exercise only the authority.
func (e *mirrorEnv) reviewPeriod(id string) {
	fp := e.addPeriod(id, domain.PeriodCloseReview)
	fp.PeriodName, fp.PeriodStart, fp.PeriodEnd = "2026-10", octStart, octEnd // the readiness fixtures are October's
	bothMatched(e.store.stubStore)
	cl := closeClients()
	e.clients.bankAccounts, e.clients.bankRecon = cl.bankAccounts, cl.bankRecon
	e.store.transitions = append(e.store.transitions,
		domain.PeriodTransition{FiscalPeriodID: id, ToState: domain.PeriodSoftClose, PrincipalID: "preparer-1"},
		domain.PeriodTransition{FiscalPeriodID: id, ToState: domain.PeriodCloseReview, PrincipalID: "preparer-1"})
}

func TestAuthority_SoftClose_AcceptedByREF05_ThenLocal(t *testing.T) {
	e := authorityEnv(t, "OPEN")
	e.addPeriod("fp", domain.PeriodOpen)
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/soft-close", nil, "preparer-1", testTenantID)
	if rr.Code != http.StatusOK {
		t.Fatalf("soft close: %d %s", rr.Code, rr.Body.String())
	}
	if e.stub.state != "SOFT_CLOSED" || e.store.periods["fp"].CloseStatus != domain.PeriodSoftClose {
		t.Fatalf("REF-05 %s, local %s; want both soft-closed", e.stub.state, e.store.periods["fp"].CloseStatus)
	}
	if got := e.stub.posts()[0].Header.Get("X-Principal-Id"); got != "preparer-1" {
		t.Errorf("SOFT_CLOSE requested by %q, want preparer-1", got)
	}
}

func TestAuthority_SoftClose_RefusedByREF05_LocalUnchanged(t *testing.T) {
	e := authorityEnv(t, "OPEN")
	e.stub.cmdStatus, e.stub.cmdCode = http.StatusForbidden, "FORBIDDEN"
	e.addPeriod("fp", domain.PeriodOpen)
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/soft-close", nil, "preparer-1", testTenantID)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "period_authority_refused") {
		t.Fatalf("want 409 period_authority_refused, got %d %s", rr.Code, rr.Body.String())
	}
	if e.store.periods["fp"].CloseStatus != domain.PeriodOpen {
		t.Fatalf("a refused soft close must not move the period, got %s", e.store.periods["fp"].CloseStatus)
	}
}

func TestAuthority_SoftClose_REF05Unreachable_LocalUnchanged(t *testing.T) {
	e := authorityEnv(t, "OPEN")
	e.stub.srv.Close()
	e.addPeriod("fp", domain.PeriodOpen)
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/soft-close", nil, "preparer-1", testTenantID)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "period_authority_unavailable") {
		t.Fatalf("want 503 period_authority_unavailable, got %d %s", rr.Code, rr.Body.String())
	}
	if e.store.periods["fp"].CloseStatus != domain.PeriodOpen {
		t.Fatalf("an unanswered soft close must not move the period, got %s", e.store.periods["fp"].CloseStatus)
	}
}

func TestAuthority_HardClose_AcceptedByREF05_ThenLocal(t *testing.T) {
	e := authorityEnv(t, "SOFT_CLOSED")
	e.reviewPeriod("fp")
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/hard-close", nil, "certifier-1", testTenantID)
	if rr.Code != http.StatusOK {
		t.Fatalf("hard close: %d %s", rr.Code, rr.Body.String())
	}
	if e.stub.state != "HARD_CLOSED" || e.store.periods["fp"].CloseStatus != domain.PeriodHardClosed {
		t.Fatalf("REF-05 %s, local %s; want both hard-closed", e.stub.state, e.store.periods["fp"].CloseStatus)
	}
	posts := e.stub.posts()
	if len(posts) != 1 || posts[0].Header.Get("X-Principal-Id") != "certifier-1" {
		t.Fatalf("want one HARD_CLOSE by certifier-1, got %d commands", len(posts))
	}
}

// The local close must not happen when REF-05 refuses; the period stays in review with no close evidence.
func TestAuthority_HardClose_RefusedByREF05_LocalUnchanged(t *testing.T) {
	e := authorityEnv(t, "SOFT_CLOSED")
	e.stub.cmdStatus, e.stub.cmdCode, e.stub.cmdOnly = http.StatusConflict, "SOD_DENIED", "hard-close"
	e.reviewPeriod("fp")
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/hard-close", nil, "certifier-1", testTenantID)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "period_authority_refused") {
		t.Fatalf("want 409 period_authority_refused, got %d %s", rr.Code, rr.Body.String())
	}
	if got := e.store.periods["fp"].CloseStatus; got != domain.PeriodCloseReview {
		t.Fatalf("a refused hard close must leave the period in review, got %s", got)
	}
	if e.stub.state != "SOFT_CLOSED" {
		t.Fatalf("REF-05 must still be soft-closed, got %s", e.stub.state)
	}
}

// A retry after REF-05 accepted but the local commit did not happen finds the step already in place
// there and completes locally.
func TestAuthority_HardClose_RetryAfterREF05AlreadyClosed_CompletesLocally(t *testing.T) {
	e := authorityEnv(t, "HARD_CLOSED")
	e.reviewPeriod("fp")
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/hard-close", nil, "certifier-1", testTenantID)
	if rr.Code != http.StatusOK || e.store.periods["fp"].CloseStatus != domain.PeriodHardClosed {
		t.Fatalf("retry: %d %s, local %s", rr.Code, rr.Body.String(), e.store.periods["fp"].CloseStatus)
	}
	if n := len(e.stub.posts()); n != 0 {
		t.Errorf("REF-05 already hard-closed: want no new command, got %d", n)
	}
}

// REF-05's reopen window must end when the approved local reopen does.
func TestAuthority_ReopenApproval_ExpiresWithTheApprovedWindow(t *testing.T) {
	e := authorityEnv(t, "HARD_CLOSED")
	e.addPeriod("fp", domain.PeriodHardClosed)
	until := time.Now().UTC().Add(36 * time.Hour).Truncate(time.Second)
	req := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/reopen-requests",
		domain.RequestReopenRequest{Reason: "post a late accrual", ReopenUntil: until}, "requester-1", testTenantID)
	if req.Code != http.StatusCreated && req.Code != http.StatusOK {
		t.Fatalf("reopen request: %d %s", req.Code, req.Body.String())
	}
	var created domain.ReopenRequest
	decodeInto(t, req.Body.Bytes(), &created)
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/reopen-requests/"+created.RequestID+"/approve", nil, "approver-1", testTenantID)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
	}
	posts := e.stub.posts()
	if len(posts) != 1 || e.stub.state != "REOPEN_AUTHORIZED" {
		t.Fatalf("REF-05 %s after %d commands", e.stub.state, len(posts))
	}
	exp, _ := posts[0].Body["expires_at"].(string)
	if got, err := time.Parse(time.RFC3339, exp); err != nil || !got.Equal(until) {
		t.Errorf("REF-05 expires_at %q, want the approved reopen_until %s", exp, until.Format(time.RFC3339))
	}
}

// REF-05 will never authorize a reopen past its maximum window, so in authoritative mode such a
// request is refused when it is filed rather than at an approval that cannot succeed.
func TestAuthority_ReopenRequest_BeyondREF05Max_Refused(t *testing.T) {
	e := authorityEnv(t, "HARD_CLOSED")
	e.addPeriod("fp", domain.PeriodHardClosed)
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/reopen-requests",
		domain.RequestReopenRequest{Reason: "post a late accrual", ReopenUntil: time.Now().Add(5 * 24 * time.Hour)}, "requester-1", testTenantID)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "invalid_reopen_window") {
		t.Fatalf("want 400 invalid_reopen_window, got %d %s", rr.Code, rr.Body.String())
	}
	if len(e.stub.snapshot()) != 0 {
		t.Error("a refused request must not reach REF-05")
	}
}

// Without the authority the ACC-14 limit (30 days) is the only one.
func TestMirrorMode_ReopenRequest_BeyondREF05Max_Accepted(t *testing.T) {
	e := newMirrorEnv(t, mirrorOpts{enabled: true, ref05State: "HARD_CLOSED"})
	e.addPeriod("fp", domain.PeriodHardClosed)
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/reopen-requests",
		domain.RequestReopenRequest{Reason: "post a late accrual", ReopenUntil: time.Now().Add(5 * 24 * time.Hour)}, "requester-1", testTenantID)
	if rr.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d %s", rr.Code, rr.Body.String())
	}
}

func TestAuthority_ReopenApproval_RefusedByREF05_StaysClosed(t *testing.T) {
	e := authorityEnv(t, "HARD_CLOSED")
	e.stub.cmdStatus, e.stub.cmdCode = http.StatusForbidden, "FORBIDDEN"
	e.addPeriod("fp", domain.PeriodHardClosed)
	req := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/reopen-requests",
		domain.RequestReopenRequest{Reason: "post a late accrual", ReopenUntil: time.Now().Add(24 * time.Hour)}, "requester-1", testTenantID)
	var created domain.ReopenRequest
	decodeInto(t, req.Body.Bytes(), &created)
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/reopen-requests/"+created.RequestID+"/approve", nil, "approver-1", testTenantID)
	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d %s", rr.Code, rr.Body.String())
	}
	if got := e.store.periods["fp"].CloseStatus; got != domain.PeriodHardClosed {
		t.Fatalf("a refused reopen must leave the period hard-closed, got %s", got)
	}
}

// PC-01: once REF-05 has accepted the hard close, the authority says the period is closed. A local failure after that must
// not lift the kernel seal, or GL would take postings into a period its authority has closed; a retry finishes the close.
func TestAuthority_HardClose_LocalFailureAfterREF05Accepted_KeepsTheKernelSeal(t *testing.T) {
	k := &stubKernel{}
	e := newMirrorEnv(t, mirrorOpts{authoritative: true, ref05State: "SOFT_CLOSED", kernel: k})
	e.reviewPeriod("fp")
	e.store.lockErr = errors.New("database unavailable")
	rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/hard-close", nil, "certifier-1", testTenantID)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("the local close fails: %d %s", rr.Code, rr.Body.String())
	}
	if e.stub.state != "HARD_CLOSED" || e.store.periods["fp"].CloseStatus != domain.PeriodCloseReview {
		t.Fatalf("REF-05 %s, local %s", e.stub.state, e.store.periods["fp"].CloseStatus)
	}
	if k.actions() != "SEAL" {
		t.Fatalf("the seal stays while the authority says closed: %s", k.actions())
	}

	e.store.lockErr = nil
	rr = doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/hard-close", nil, "certifier-1", testTenantID)
	if rr.Code != http.StatusOK || e.store.periods["fp"].CloseStatus != domain.PeriodHardClosed {
		t.Fatalf("the retry completes the close: %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(k.actions(), "REOPEN") {
		t.Fatalf("nothing lifted the seal: %s", k.actions())
	}
}

// The contrast: when REF-05 refuses, the period is not closed anywhere, so the seal this request took is lifted again.
func TestAuthority_HardClose_RefusedByREF05_LiftsTheKernelSeal(t *testing.T) {
	k := &stubKernel{}
	e := newMirrorEnv(t, mirrorOpts{authoritative: true, ref05State: "SOFT_CLOSED", kernel: k})
	e.stub.cmdStatus, e.stub.cmdCode, e.stub.cmdOnly = http.StatusConflict, "SOD_DENIED", "hard-close"
	e.reviewPeriod("fp")
	if rr := doReqAs(e.router, http.MethodPost, "/v1/close/periods/fp/hard-close", nil, "certifier-1", testTenantID); rr.Code != http.StatusConflict {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if k.actions() != "SEAL,REOPEN" {
		t.Fatalf("a close the authority refused lifts its seal: %s", k.actions())
	}
}
