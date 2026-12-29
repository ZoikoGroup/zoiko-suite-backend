package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract/banking"
	"zoiko.io/eventing/adapter"
	"zoiko.io/eventing/signature"
	"zoiko.io/identity-envelope/apicontract"
	"zoiko.io/payment-status-svc/internal/callbacks"
	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/handler"
	"zoiko.io/payment-status-svc/internal/middleware"
	"zoiko.io/payment-status-svc/internal/store"
)

// TR-18b2d (B16): every refusal is an RFC 9457 problem document; a command
// that contradicts a governed final state, or that meets an open
// provider/statement conflict, is FINAL_STATE_CONFLICT, and a provider
// callback signed outside its replay window is CALLBACK_REPLAYED.

const (
	reqID18b2d  = "req-18b2d-0001"
	corrID18b2d = "corr-18b2d"
)

// send18b2d mounts the router behind the request-id and capture middlewares,
// as cmd/server does, and sends the request with known ids.
func send18b2d(t *testing.T, r http.Handler, method, path string, body any, principalID, idempotencyKey string, hdr http.Header) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	switch b := body.(type) {
	case nil:
	case string:
		raw = []byte(b)
	default:
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", testTenant)
	if principalID != "" {
		req.Header.Set("X-Principal-Id", principalID)
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("X-Request-Id", reqID18b2d)
	req.Header.Set("X-Correlation-ID", corrID18b2d)
	w := httptest.NewRecorder()
	apicontract.RequestID(apicontract.CaptureRequest(r)).ServeHTTP(w, req)
	return w
}

func problem18b2d(t *testing.T, w *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if w.Code != status || w.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("want %d problem+json, got %d %q: %s", status, w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if body["code"] != code || body["error"] != code || body["status"] != float64(status) ||
		body["request_id"] != reqID18b2d || body["correlation_id"] != corrID18b2d ||
		body["instance"] != "urn:zoikosuite:problem:"+reqID18b2d || w.Header().Get("X-Request-Id") != reqID18b2d {
		t.Fatalf("want code %s with the request's ids: %v", code, body)
	}
	return body
}

func type18b2d(t *testing.T, body map[string]any, pt banking.ProblemType) {
	t.Helper()
	if body["type"] != pt.URI() || body["title"] != pt.Title() {
		t.Fatalf("want %s: %v", pt, body)
	}
}

// ownType18b2d: a code that is no §4 condition keeps its own type URI.
func ownType18b2d(t *testing.T, body map[string]any) {
	t.Helper()
	code, _ := body["code"].(string)
	if body["type"] != "https://api.zoikosuite.com/problems/"+strings.ReplaceAll(code, "_", "-") {
		t.Fatalf("%s carries a §4 type it is not: %v", code, body)
	}
}

// paymentIn records a payment and moves it to status through the signed
// legacy webhook (the way a real provider moves it).
func paymentIn(t *testing.T, st *stubStore, r http.Handler, status domain.ExecutionStatus) *domain.PaymentExecutionState {
	t.Helper()
	p := recordPayment(t, r)
	if status != domain.StatusPrepared {
		if w := postWebhook(r, domain.ProviderCallbackPayload{PaymentID: p.PaymentID, ProviderEventRef: "evt-18b2d-" + string(status), ReportedStatus: status}, testSecret); w.Code != http.StatusOK {
			t.Fatalf("webhook to %s: %d %s", status, w.Code, w.Body.String())
		}
	}
	if got := st.payments[p.PaymentID].Status; got != status {
		t.Fatalf("payment is %s, want %s", got, status)
	}
	return p
}

func TestTR18b2d_ACommandAgainstAFinalStateIsFinalStateConflict(t *testing.T) {
	for _, c := range []struct {
		name   string
		status domain.ExecutionStatus
		cmd    string
		body   any
		detail string
	}{
		{"return a rejected payment", domain.StatusRejected, "return", domain.RecordReturnRequest{ProviderEventRef: "evt-r1", Reason: "r"},
			"only a SETTLED payment may be returned (the payment is REJECTED, a governed final state)"},
		{"cancel a settled payment", domain.StatusSettled, "cancel", domain.CancelRequest{Reason: "r"},
			"payment can no longer be cancelled (the payment is SETTLED, a governed final state)"},
	} {
		st := newStubStore()
		r := newTestRouter(st, &stubAuthz{})
		p := paymentIn(t, st, r, c.status)
		body := problem18b2d(t, send18b2d(t, r, http.MethodPost, "/bnk07/payments/"+p.PaymentID+"/"+c.cmd, c.body, "principal-reviewer", "", nil),
			http.StatusConflict, "final_state_conflict")
		type18b2d(t, body, banking.ProblemFinalStateConflict)
		if body["detail"] != c.detail || body["retryable"] != false {
			t.Errorf("%s: %v", c.name, body)
		}
		if st.payments[p.PaymentID].Status != c.status {
			t.Errorf("%s changed the payment to %s", c.name, st.payments[p.PaymentID].Status)
		}
	}
}

// A step the lifecycle does not allow from a status that is NOT final is an
// invalid transition, not a final-state conflict.
func TestTR18b2d_ANonFinalStateRefusalIsAnInvalidTransition(t *testing.T) {
	for _, c := range []struct {
		status domain.ExecutionStatus
		cmd    string
		body   any
		detail string
	}{
		{domain.StatusPrepared, "return", domain.RecordReturnRequest{ProviderEventRef: "evt-r2", Reason: "r"}, "only a SETTLED payment may be returned"},
		{domain.StatusAccepted, "return", domain.RecordReturnRequest{ProviderEventRef: "evt-r3", Reason: "r"}, "only a SETTLED payment may be returned"},
		{domain.StatusAccepted, "cancel", domain.CancelRequest{Reason: "r"}, "payment can no longer be cancelled"},
		{domain.StatusPending, "cancel", domain.CancelRequest{Reason: "r"}, "payment can no longer be cancelled"},
	} {
		st := newStubStore()
		r := newTestRouter(st, &stubAuthz{})
		p := paymentIn(t, st, r, c.status)
		body := problem18b2d(t, send18b2d(t, r, http.MethodPost, "/bnk07/payments/"+p.PaymentID+"/"+c.cmd, c.body, "principal-reviewer", "", nil),
			http.StatusConflict, "invalid_transition")
		ownType18b2d(t, body)
		if body["detail"] != c.detail {
			t.Errorf("%s from %s: %v", c.cmd, c.status, body)
		}
	}
}

// racingStore settles the payment between the handler's read and its write,
// as a concurrent callback does: the refusal is the store's, a lost race.
type racingStore struct{ *stubStore }

func (s racingStore) CancelPayment(ctx context.Context, paymentID string, req domain.CancelRequest, principalID, correlationID string) (*domain.PaymentExecutionState, error) {
	s.payments[paymentID].Status = domain.StatusSettled
	return s.stubStore.CancelPayment(ctx, paymentID, req, principalID, correlationID)
}

func (s racingStore) RecordReturn(ctx context.Context, paymentID string, req domain.RecordReturnRequest, principalID string) (*domain.PaymentExecutionState, error) {
	s.payments[paymentID].Status = domain.StatusReturned
	return s.stubStore.RecordReturn(ctx, paymentID, req, principalID)
}

func TestTR18b2d_ALostRaceIsAnInvalidTransition(t *testing.T) {
	for _, c := range []struct {
		status domain.ExecutionStatus
		cmd    string
		body   any
		detail string
	}{
		{domain.StatusPrepared, "cancel", domain.CancelRequest{Reason: "r"}, "payment can no longer be cancelled"},
		{domain.StatusSettled, "return", domain.RecordReturnRequest{ProviderEventRef: "evt-race", Reason: "r"},
			"only a SETTLED payment may be returned, and each return event may only be applied once"},
	} {
		st := newStubStore()
		r := chi.NewRouter()
		handler.RegisterRoutes(r, handler.New(racingStore{st}, &stubAuthz{}, testSecret, zap.NewNop()), middleware.TenantContext())
		p := paymentIn(t, st, r, c.status)
		body := problem18b2d(t, send18b2d(t, r, http.MethodPost, "/bnk07/payments/"+p.PaymentID+"/"+c.cmd, c.body, "principal-reviewer", "", nil),
			http.StatusConflict, "invalid_transition")
		if body["detail"] != c.detail {
			t.Errorf("%s: %v", c.cmd, body)
		}
	}
}

func TestTR18b2d_AFinalityDecisionOnAFinalPaymentIsFinalStateConflict(t *testing.T) {
	for _, path := range []string{"confirm-settlement", "record-rejection"} {
		st := newStubStore()
		r := newTestRouter(st, &stubAuthz{})
		p := paymentIn(t, st, r, domain.StatusSettled)
		var req any = confirmRequest()
		if path == "record-rejection" {
			req = rejectionRequest()
		}
		body := problem18b2d(t, send18b2d(t, r, http.MethodPost, "/bnk07/payments/"+p.PaymentID+"/"+path, req, "principal-reviewer", "idem-18b2d-"+path, nil),
			http.StatusConflict, "final_state_conflict")
		type18b2d(t, body, banking.ProblemFinalStateConflict)
		if body["detail"] != "payment is already in a governed final state or cannot accept this finality decision" {
			t.Errorf("%s: %v", path, body)
		}
	}
}

func TestTR18b2d_AnOpenConflictIsFinalStateConflict(t *testing.T) {
	for _, c := range []struct {
		path string
		body any
		key  string
	}{
		{"confirm-settlement", confirmRequest(), "idem-18b2d-open-1"},
		{"record-rejection", rejectionRequest(), "idem-18b2d-open-2"},
		{"poll", domain.ProviderCallbackPayload{ReportedStatus: domain.StatusAccepted}, ""},
	} {
		st := newStubStore()
		r := newTestRouter(st, &stubAuthz{})
		p := recordPayment(t, r)
		st.payments[p.PaymentID].HasOpenConflict = true
		body := problem18b2d(t, send18b2d(t, r, http.MethodPost, "/bnk07/payments/"+p.PaymentID+"/"+c.path, c.body, "principal-reviewer", c.key, nil),
			http.StatusConflict, "open_status_conflict")
		type18b2d(t, body, banking.ProblemFinalStateConflict)
		if body["detail"] != domain.ErrOpenConflictExists.Error() {
			t.Errorf("%s: %v", c.path, body)
		}
	}
	// the signed legacy webhook meets the same open conflict
	st := newStubStore()
	r := newTestRouter(st, &stubAuthz{})
	p := recordPayment(t, r)
	st.payments[p.PaymentID].HasOpenConflict = true
	w := postWebhook(apicontract.RequestID(apicontract.CaptureRequest(r)), domain.ProviderCallbackPayload{PaymentID: p.PaymentID, ProviderEventRef: "evt-open", ReportedStatus: domain.StatusSettled}, testSecret)
	if w.Code != http.StatusConflict || w.Header().Get("Content-Type") != "application/problem+json" || !strings.Contains(w.Body.String(), `"code":"open_status_conflict"`) ||
		!strings.Contains(w.Body.String(), banking.ProblemFinalStateConflict.URI()) {
		t.Fatalf("legacy webhook: %d %s", w.Code, w.Body.String())
	}
	// resolving a conflict that is not open is its own code, no §4 type
	st.payments[p.PaymentID].HasOpenConflict = false
	body := problem18b2d(t, send18b2d(t, r, http.MethodPost, "/bnk07/payments/"+p.PaymentID+"/resolve-conflict",
		domain.ResolveConflictRequest{FinalStatus: domain.StatusSettled, Reason: "r"}, "principal-reviewer", "", nil), http.StatusConflict, "no_open_conflict")
	ownType18b2d(t, body)
}

func TestTR18b2d_TheOtherRefusalsKeepTheirOwnCodes(t *testing.T) {
	st := newStubStore()
	r := newTestRouter(st, &stubAuthz{})
	p := paymentIn(t, st, r, domain.StatusAccepted)
	base := "/bnk07/payments/" + p.PaymentID

	// a sentence becomes the detail under the status's own code
	body := problem18b2d(t, send18b2d(t, r, http.MethodPost, base+"/return", domain.RecordReturnRequest{}, "principal-reviewer", "", nil), http.StatusBadRequest, "invalid_request")
	if body["detail"] != "reason is required" {
		t.Errorf("%v", body)
	}
	problem18b2d(t, send18b2d(t, r, http.MethodPost, base+"/cancel", "{", "principal-reviewer", "", nil), http.StatusBadRequest, "invalid_request_body")
	problem18b2d(t, send18b2d(t, r, http.MethodGet, base, nil, "", "", nil), http.StatusUnauthorized, "identity_missing")
	problem18b2d(t, send18b2d(t, r, http.MethodGet, "/bnk07/payments/no-such-payment", nil, "principal-reviewer", "", nil), http.StatusNotFound, "payment_not_found")
	problem18b2d(t, send18b2d(t, r, http.MethodPost, base+"/confirm-settlement", confirmRequest(), "principal-reviewer", "", nil), http.StatusBadRequest, "idempotency_key_required")
	problem18b2d(t, send18b2d(t, r, http.MethodPost, base+"/confirm-settlement", confirmRequest(), "principal-operator", "idem-18b2d-sod", nil), http.StatusForbidden, "segregation_of_duties")
	bad := confirmRequest()
	bad.EvidenceReference = ""
	problem18b2d(t, send18b2d(t, r, http.MethodPost, base+"/confirm-settlement", bad, "principal-reviewer", "idem-18b2d-bad", nil), http.StatusBadRequest, "invalid_finality_request")
	if w := send18b2d(t, r, http.MethodPost, base+"/confirm-settlement", confirmRequest(), "principal-reviewer", "idem-18b2d-key", nil); w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	changed := confirmRequest()
	changed.Reason = "another reason"
	problem18b2d(t, send18b2d(t, r, http.MethodPost, base+"/confirm-settlement", changed, "principal-reviewer", "idem-18b2d-key", nil), http.StatusConflict, "idempotency_key_conflict")

	denied := newTestRouter(st, &stubAuthz{deny: true})
	problem18b2d(t, send18b2d(t, denied, http.MethodGet, base, nil, "principal-reviewer", "", nil), http.StatusForbidden, "authorization_denied")

	// the signed legacy webhook
	body = problem18b2d(t, send18b2d(t, r, http.MethodPost, "/bnk07/webhooks/provider-callback", `{"payment_id":"x"}`, "", "",
		http.Header{"X-Webhook-Signature": {"sha256=" + strings.Repeat("0", 64)}}), http.StatusUnauthorized, "signature_invalid")
	ownType18b2d(t, body)
}

// ── profile-driven provider callbacks (INT-07) ───────────────────────────────

const cbTenant18b2d = "7e57ab1e-0000-4000-8000-0000000018b2"
const cbBody18b2d = `{"event_id":"E1","payment_id":"P1","status":"BOOK","at":"2026-01-02T03:04:05Z"}`

type secrets18b2d struct{ err error }

func (s secrets18b2d) Secrets(context.Context, string, string) ([][]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	return [][]byte{[]byte("s3cret")}, nil
}

type receipts18b2d struct{ calls int }

func (s *receipts18b2d) ApplyProviderCallback(context.Context, store.CallbackInput) (*store.CallbackResult, error) {
	s.calls++
	return &store.CallbackResult{Outcome: store.OutcomeApplied}, nil
}

func (s *receipts18b2d) ListReceipts(context.Context, string, bool, string, int) ([]store.Receipt, error) {
	return nil, nil
}

func callbackRouter18b2d(sec secrets18b2d, now time.Time) (http.Handler, *receipts18b2d) {
	rs := &receipts18b2d{}
	p := &callbacks.Processor{
		Config: callbacks.Config{"simbank": {Callback: adapter.Callback{
			Scheme: "zoiko-v1", ToleranceSeconds: 300, EventRefPath: "event_id", PaymentRefPath: "payment_id", StatusPath: "status", EventTimePath: "at",
			StatusMap: map[string]string{"BOOK": "SETTLED"},
		}}},
		Secrets: sec, Store: rs, Guard: signature.NewMemoryGuard(100, func() time.Time { return now }),
		Log: zap.NewNop(), Now: func() time.Time { return now },
	}
	r := chi.NewRouter()
	handler.RegisterRoutes(r, handler.New(newStubStore(), &stubAuthz{}, testSecret, zap.NewNop()).WithCallbacks(p, rs), middleware.TenantContext())
	return r, rs
}

func signed18b2d(at time.Time, eventID string) http.Header {
	s, _ := signature.Sign(context.Background(), at, eventID, []byte(cbBody18b2d), signature.LocalSigner([]byte("s3cret")))
	return http.Header{"X-Zoiko-Signature": {s}, "X-Zoiko-Event-Id": {eventID}}
}

const cbPath18b2d = "/bnk07/webhooks/provider-callback/simbank/" + cbTenant18b2d

func TestTR18b2d_ACallbackOutsideItsReplayWindowIsCallbackReplayed(t *testing.T) {
	now := time.Now().UTC()
	r, rs := callbackRouter18b2d(secrets18b2d{}, now)
	for _, at := range []time.Time{now.Add(-time.Hour), now.Add(time.Hour)} {
		body := problem18b2d(t, send18b2d(t, r, http.MethodPost, cbPath18b2d, cbBody18b2d, "", "", signed18b2d(at, "ev-stale")),
			http.StatusUnauthorized, "outside_replay_window")
		type18b2d(t, body, banking.ProblemCallbackReplayed)
		if _, has := body["detail"]; has || body["retryable"] != false {
			t.Errorf("%v", body)
		}
	}
	if rs.calls != 0 {
		t.Fatalf("a replayed callback reached the store %d times", rs.calls)
	}
	// inside the window it is applied, and the same signed message again is a
	// duplicate: answered 200 (idempotent), never a refusal
	for i, outcome := range []string{store.OutcomeApplied, store.OutcomeDuplicate} {
		w := send18b2d(t, r, http.MethodPost, cbPath18b2d, cbBody18b2d, "", "", signed18b2d(now, "ev-1"))
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || !strings.Contains(w.Body.String(), `"outcome":"`+outcome+`"`) {
			t.Fatalf("call %d: %d %q %s", i, w.Code, w.Header().Get("Content-Type"), w.Body.String())
		}
	}
	if rs.calls != 1 {
		t.Fatalf("store calls %d", rs.calls)
	}
}

func TestTR18b2d_OtherCallbackRefusalsKeepTheirOwnCodes(t *testing.T) {
	now := time.Now().UTC()
	r, _ := callbackRouter18b2d(secrets18b2d{}, now)
	ownType18b2d(t, problem18b2d(t, send18b2d(t, r, http.MethodPost, cbPath18b2d, cbBody18b2d, "", "", http.Header{"X-Zoiko-Signature": {"t=1,v1=00"}}),
		http.StatusUnauthorized, "signature_invalid"))
	ownType18b2d(t, problem18b2d(t, send18b2d(t, r, http.MethodPost, "/bnk07/webhooks/provider-callback/nobank/"+cbTenant18b2d, cbBody18b2d, "", "", nil),
		http.StatusNotFound, "unknown_provider"))

	// correctly signed, but not a callback the profile can read: a 400 refusal
	raw := "not json"
	sig, _ := signature.Sign(context.Background(), now, "ev-bad", []byte(raw), signature.LocalSigner([]byte("s3cret")))
	ownType18b2d(t, problem18b2d(t, send18b2d(t, r, http.MethodPost, cbPath18b2d, raw, "", "", http.Header{"X-Zoiko-Signature": {sig}, "X-Zoiko-Event-Id": {"ev-bad"}}),
		http.StatusBadRequest, "malformed_callback"))

	// a secret store outage: retryable, with the provider told when to retry
	down, _ := callbackRouter18b2d(secrets18b2d{err: errors.New("vault down")}, now)
	w := send18b2d(t, down, http.MethodPost, cbPath18b2d, cbBody18b2d, "", "", signed18b2d(now, "ev-2"))
	body := problem18b2d(t, w, http.StatusServiceUnavailable, "secret_unavailable")
	if body["retryable"] != true || w.Header().Get("Retry-After") != "30" {
		t.Errorf("%v %v", body, w.Header())
	}

	// callbacks not enabled
	off := newTestRouterWithCallbacks(newStubStore(), &stubAuthz{}, &stubReceipts{})
	problem18b2d(t, send18b2d(t, off, http.MethodPost, cbPath18b2d, cbBody18b2d, "", "", nil), http.StatusNotFound, "provider_callbacks_disabled")
}
