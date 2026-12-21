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

// Tracker ID-01 (A11): RunSubledgerControl claims its Idempotency-Key. A retry returns the original run and appends nothing; the
// same key with another request is a conflict; no key is refused.
func TestRunSubledgerControl_RetryUnderSameKeyReturnsTheOriginalRun(t *testing.T) {
	s := newStubStore()
	cl := &stubClients{
		controlAccountCodes: map[string]string{"AP_CONTROL": "2000-AP"},
		apSubledgerTotal:    5000.00,
		trialBalances:       map[string]float64{"2000-AP": 5000.00},
	}
	r := newRouter(s, &stubAuthZ{}, cl)
	req := domain.RunSubledgerControlRequest{LegalEntityID: "le-1", FiscalPeriod: "2026-08", Subledger: "AP", ControlAccountMappingKey: "AP_CONTROL", Source: domain.ControlSourceTotalsDiagnostic}

	first := doReqKeyed(r, http.MethodPost, "/v1/subledger-control/runs/", req, "principal-1", testTenantID, "key-1")
	if first.Code != http.StatusCreated {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	var a domain.SubledgerControlRun
	_ = json.NewDecoder(first.Body).Decode(&a)

	// The ledger moved and the subledger service is unreachable now: the retry must still answer with what was recorded.
	cl.trialBalErr = errors.New("general-ledger-svc unreachable")
	cl.apSubledgerErr = errors.New("accounts-payable-svc unreachable")
	retry := doReqKeyed(r, http.MethodPost, "/v1/subledger-control/runs/", req, "principal-1", testTenantID, "key-1")
	if retry.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body.String())
	}
	var b domain.SubledgerControlRun
	_ = json.NewDecoder(retry.Body).Decode(&b)
	if b.ControlRunID != a.ControlRunID || b.Status != "MATCHED" {
		t.Fatalf("the retry must return the original run: %+v vs %+v", b, a)
	}
	if len(s.controlRuns) != 1 {
		t.Fatalf("a retry must not append a second run, got %d", len(s.controlRuns))
	}

	other := req
	other.FiscalPeriod = "2026-09"
	if rr := doReqKeyed(r, http.MethodPost, "/v1/subledger-control/runs/", other, "principal-1", testTenantID, "key-1"); rr.Code != http.StatusConflict {
		t.Fatalf("same key, different request: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReqKeyed(r, http.MethodPost, "/v1/subledger-control/runs/", req, "principal-1", testTenantID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("no key: %d %s", rr.Code, rr.Body.String())
	}
	if len(s.controlRuns) != 1 {
		t.Fatalf("refused requests must not record runs, got %d", len(s.controlRuns))
	}
}

// Tracker ID-01 (A11): VerifyTracePath claims its Idempotency-Key: one verification per key; a retry returns the first verdict.
func TestVerifyTracePath_RetryUnderSameKeyReturnsTheFirstVerification(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	req := domain.VerifyTracePathRequest{LegalEntityID: "le-1", FromType: "invoice", FromID: "inv-1", ToID: "j-1"}
	first := doReqKeyed(r, http.MethodPost, "/v1/lineage/verify-path", req, "principal-1", testTenantID, "k-trace")
	if first.Code != http.StatusOK {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	var a domain.TracePathVerification
	_ = json.NewDecoder(first.Body).Decode(&a)
	retry := doReqKeyed(r, http.MethodPost, "/v1/lineage/verify-path", req, "principal-1", testTenantID, "k-trace")
	var b domain.TracePathVerification
	_ = json.NewDecoder(retry.Body).Decode(&b)
	if retry.Code != http.StatusOK || b.VerificationID != a.VerificationID || len(s.tracePathVerifications) != 1 {
		t.Fatalf("retry: %d %+v vs %+v, records %d", retry.Code, b, a, len(s.tracePathVerifications))
	}
	other := req
	other.ToID = "j-2"
	if rr := doReqKeyed(r, http.MethodPost, "/v1/lineage/verify-path", other, "principal-1", testTenantID, "k-trace"); rr.Code != http.StatusConflict {
		t.Fatalf("conflict: %d", rr.Code)
	}
	if rr := doReqKeyed(r, http.MethodPost, "/v1/lineage/verify-path", req, "principal-1", testTenantID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("no key: %d", rr.Code)
	}
}

// Tracker ID-01 (A11): RequestReopen claims its Idempotency-Key. A retry returns the request the first attempt created (200), not
// 409 reopen_request_pending, and still does after that request was decided; another request under the key is a conflict.
func TestRequestReopen_RetryUnderSameKeyReturnsTheOriginalRequest(t *testing.T) {
	s := newStubStore()
	s.periods["fp-r"] = &domain.FiscalPeriod{FiscalPeriodID: "fp-r", TenantID: testTenantID, LegalEntityID: "le-1", CloseStatus: domain.PeriodHardClosed}
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	body := domain.RequestReopenRequest{Reason: "misposting found", ReopenUntil: time.Now().UTC().Add(48 * time.Hour)}

	first := doReqKeyed(r, http.MethodPost, "/v1/close/periods/fp-r/reopen-requests", body, "accountant-1", testTenantID, "k-reopen")
	if first.Code != http.StatusCreated {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	var a domain.ReopenRequest
	_ = json.NewDecoder(first.Body).Decode(&a)

	retry := doReqKeyed(r, http.MethodPost, "/v1/close/periods/fp-r/reopen-requests", body, "accountant-1", testTenantID, "k-reopen")
	var b domain.ReopenRequest
	_ = json.NewDecoder(retry.Body).Decode(&b)
	if retry.Code != http.StatusOK || b.RequestID != a.RequestID || len(s.reopenRequests) != 1 {
		t.Fatalf("retry: %d %+v (requests %d)", retry.Code, b, len(s.reopenRequests))
	}

	// A different key while the first is pending is still the real 409: one pending request per period.
	if rr := doReqKeyed(r, http.MethodPost, "/v1/close/periods/fp-r/reopen-requests", body, "accountant-2", testTenantID, "k-other"); rr.Code != http.StatusConflict {
		t.Fatalf("another caller's request while one is pending: %d", rr.Code)
	}
	// The same key on another period, or with another body, is a key conflict.
	other := body
	other.Reason = "different reason"
	if rr := doReqKeyed(r, http.MethodPost, "/v1/close/periods/fp-r/reopen-requests", other, "accountant-1", testTenantID, "k-reopen"); rr.Code != http.StatusConflict ||
		!strings.Contains(rr.Body.String(), "idempotency_key_conflict") {
		t.Fatalf("same key, other body: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReqKeyed(r, http.MethodPost, "/v1/close/periods/fp-r/reopen-requests", body, "accountant-1", testTenantID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("no key: %d", rr.Code)
	}
}

// Tracker ID-01 (A11): both ACC-16 snapshot creates claim their Idempotency-Key. A retry returns the first DRAFT; the
// from-trial-balance retry is answered even while the ledger is unreachable; a key used for one create is a conflict for the other.
func TestFinancialSnapshotCreates_RetryUnderSameKeyReturnsTheFirstDraft(t *testing.T) {
	s := newStubStore()
	cl := &stubClients{}
	r := newRouter(s, &stubAuthZ{}, cl)

	plain := domain.CreateFinancialSnapshotRequest{LegalEntityID: "le-1", Purpose: "board_pack", Content: `{"x":1}`}
	a := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/", plain, "preparer-1", testTenantID, "k-snap")
	b := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/", plain, "preparer-1", testTenantID, "k-snap")
	var sa, sb domain.FinancialSnapshot
	_ = json.NewDecoder(a.Body).Decode(&sa)
	_ = json.NewDecoder(b.Body).Decode(&sb)
	if a.Code != http.StatusCreated || b.Code != http.StatusOK || sa.SnapshotID != sb.SnapshotID || len(s.snapshots) != 1 {
		t.Fatalf("plain: %d/%d %s/%s snapshots=%d", a.Code, b.Code, sa.SnapshotID, sb.SnapshotID, len(s.snapshots))
	}

	tb := domain.CreateFinancialSnapshotFromTrialBalanceRequest{LegalEntityID: "le-1", FiscalPeriod: "2026-01", Purpose: "month_end_close", Currency: "USD"}
	if rr := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/from-trial-balance", tb, "preparer-1", testTenantID, "k-snap"); rr.Code != http.StatusConflict {
		t.Fatalf("a key used for the plain create is a conflict for the other: %d %s", rr.Code, rr.Body.String())
	}
	first := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/from-trial-balance", tb, "preparer-1", testTenantID, "k-tb")
	if first.Code != http.StatusCreated {
		t.Fatalf("tb first: %d %s", first.Code, first.Body.String())
	}
	cl.trialBalDecimalErr = errors.New("general-ledger-svc unreachable")
	retry := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/from-trial-balance", tb, "preparer-1", testTenantID, "k-tb")
	if retry.Code != http.StatusOK || len(s.snapshots) != 2 {
		t.Fatalf("tb retry with the ledger down must return the first draft: %d %s (snapshots %d)", retry.Code, retry.Body.String(), len(s.snapshots))
	}
	if rr := doReqKeyed(r, http.MethodPost, "/v1/financial-snapshots/", plain, "preparer-1", testTenantID, ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("no key: %d", rr.Code)
	}
}

// Tracker ID-01 (A11): expected_version on the commands that change an approved/active schedule. No If-Match is 428, a stale one is
// 412 and changes nothing, the current one is recorded, and a retry under the same Idempotency-Key is still answered with the
// original result even though the version has moved since. Since PC-06 an amend records a request a second person approves; the
// approval is what changes the terms and advances the version.
func TestScheduleCommands_ExpectedVersion(t *testing.T) {
	s := newStubStore()
	s.schedules["sch-v"] = &domain.AccrualSchedule{ScheduleID: "sch-v", LegalEntityID: "le-1", Status: domain.AccrualStatusApproved, TotalAmount: 900, PeriodCount: 3, Version: 4}
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	amend := domain.AmendFutureScheduleRequest{TotalAmount: 1200, PeriodCount: 3, Reason: "fee revised"}

	if rr := doReqIfMatch(r, http.MethodPost, "/v1/accruals/sch-v/amend", amend, "preparer-1", testTenantID, "k-a1", ""); rr.Code != http.StatusPreconditionRequired {
		t.Fatalf("no If-Match: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReqIfMatch(r, http.MethodPost, "/v1/accruals/sch-v/amend", amend, "preparer-1", testTenantID, "k-a2", `"3"`); rr.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match: %d %s", rr.Code, rr.Body.String())
	}
	if s.schedules["sch-v"].TotalAmount != 900 {
		t.Fatal("a refused amend must change nothing")
	}
	ok := doReqIfMatch(r, http.MethodPost, "/v1/accruals/sch-v/amend", amend, "preparer-1", testTenantID, "k-a3", `W/"4"`)
	if ok.Code != http.StatusAccepted || s.schedules["sch-v"].TotalAmount != 900 {
		t.Fatalf("current version: %d %s %+v", ok.Code, ok.Body.String(), s.schedules["sch-v"])
	}
	var pending domain.ScheduleAmendment
	_ = json.Unmarshal(ok.Body.Bytes(), &pending)
	if rr := doReqIfMatch(r, http.MethodPost, "/v1/accruals/sch-v/amendments/"+pending.AmendmentID+"/approve", nil, "approver-1", testTenantID, "k-ap", ""); rr.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
	}
	if s.schedules["sch-v"].TotalAmount != 1200 || s.schedules["sch-v"].Version != 5 {
		t.Fatalf("approval applies the terms and advances the version: %+v", s.schedules["sch-v"])
	}
	if rr := doReqIfMatch(r, http.MethodPost, "/v1/accruals/sch-v/amend", amend, "preparer-1", testTenantID, "k-a3", `"4"`); rr.Code != http.StatusAccepted {
		t.Fatalf("a retry under the same key replays even though the version moved: %d %s", rr.Code, rr.Body.String())
	}
	// A second amender who read version 4 cannot overwrite the first amendment unseen.
	other := domain.AmendFutureScheduleRequest{TotalAmount: 700, PeriodCount: 3, Reason: "fee cut"}
	if rr := doReqIfMatch(r, http.MethodPost, "/v1/accruals/sch-v/amend", other, "preparer-2", testTenantID, "k-a4", `"4"`); rr.Code != http.StatusPreconditionFailed {
		t.Fatalf("lost update: %d %s", rr.Code, rr.Body.String())
	}
	if s.schedules["sch-v"].TotalAmount != 1200 {
		t.Fatal("the first amendment must survive")
	}
}
