package handler_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/handler"
)

type aliasResponse struct {
	Data  []domain.SettlementAlias `json:"data"`
	Count int                      `json:"count"`
}

func lookupAlias(t *testing.T, r http.Handler, entity, ref string) (int, aliasResponse) {
	t.Helper()
	w := doRequestAs(r, http.MethodPost, "/bnk07/settlement-aliases/lookup",
		domain.SettlementAliasLookupRequest{LegalEntityID: entity, Reference: ref}, testTenant, "principal-reader")
	var resp aliasResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return w.Code, resp
}

func TestSettlementAlias_ResolvesOnlySettledEvidenceByEitherReference(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{})
	p := recordPayment(t, r)

	// Not settled yet: nothing resolves.
	if code, resp := lookupAlias(t, r, testLegalEntity, "bank-settlement-1"); code != 200 || resp.Count != 0 {
		t.Fatalf("unsettled payment must not resolve: %d %+v", code, resp)
	}
	if w := doRequestWithIdempotency(r, http.MethodPost, "/bnk07/payments/"+p.PaymentID+"/confirm-settlement", confirmRequest(), testTenant, "principal-reviewer", "idem-alias-1"); w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	for _, ref := range []string{"bank-settlement-1", "provider-settlement-1"} {
		code, resp := lookupAlias(t, r, testLegalEntity, ref)
		if code != 200 || resp.Count != 1 || resp.Data[0].PaymentID != p.PaymentID || resp.Data[0].SourceReference != "run-instruction-1" {
			t.Fatalf("ref %q should resolve to the payment: %d %+v", ref, code, resp)
		}
	}
	// Unknown reference and a different legal entity never resolve.
	if _, resp := lookupAlias(t, r, testLegalEntity, "nope"); resp.Count != 0 {
		t.Fatalf("unknown reference resolved: %+v", resp)
	}
	if _, resp := lookupAlias(t, r, "le-other", "bank-settlement-1"); resp.Count != 0 {
		t.Fatalf("other legal entity resolved: %+v", resp)
	}
}

func TestSettlementAlias_RejectionAndOpenConflictNeverResolve(t *testing.T) {
	st := newStubStore()
	r := newTestRouter(st, &stubAuthz{})
	p := recordPayment(t, r)
	if w := doRequestWithIdempotency(r, http.MethodPost, "/bnk07/payments/"+p.PaymentID+"/record-rejection", rejectionRequest(), testTenant, "principal-reviewer", "idem-alias-rej"); w.Code != http.StatusOK {
		t.Fatalf("reject: %d %s", w.Code, w.Body.String())
	}
	if _, resp := lookupAlias(t, r, testLegalEntity, "bank-rejection-1"); resp.Count != 0 {
		t.Fatalf("rejection evidence must not resolve: %+v", resp)
	}

	st2 := newStubStore()
	r2 := newTestRouter(st2, &stubAuthz{})
	q := recordPayment(t, r2)
	if w := doRequestWithIdempotency(r2, http.MethodPost, "/bnk07/payments/"+q.PaymentID+"/confirm-settlement", confirmRequest(), testTenant, "principal-reviewer", "idem-alias-2"); w.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	if _, resp := lookupAlias(t, r2, testLegalEntity, "bank-settlement-1"); resp.Count != 1 {
		t.Fatalf("precondition: settled alias must resolve: %+v", resp)
	}
	// An open conflict withdraws the alias (fail closed).
	st2.payments[q.PaymentID].HasOpenConflict = true
	if _, resp := lookupAlias(t, r2, testLegalEntity, "bank-settlement-1"); resp.Count != 0 {
		t.Fatalf("conflicted payment must not resolve: %+v", resp)
	}
}

func TestSettlementAlias_RequestValidationAndAuthorization(t *testing.T) {
	az := &stubAuthz{}
	r := newTestRouter(newStubStore(), az)
	if code, _ := lookupAlias(t, r, "", "x"); code != http.StatusBadRequest {
		t.Fatalf("missing entity: %d", code)
	}
	if code, _ := lookupAlias(t, r, testLegalEntity, "   "); code != http.StatusBadRequest {
		t.Fatalf("blank reference: %d", code)
	}
	long := make([]byte, 201)
	for i := range long {
		long[i] = 'a'
	}
	if code, _ := lookupAlias(t, r, testLegalEntity, string(long)); code != http.StatusBadRequest {
		t.Fatalf("oversize reference: %d", code)
	}
	az.actions = nil
	if code, _ := lookupAlias(t, r, testLegalEntity, "ref"); code != http.StatusOK {
		t.Fatalf("valid lookup: %d", code)
	}
	if len(az.actions) != 1 || az.actions[0] != handler.PaymentStatusRead {
		t.Fatalf("lookup must authorize PAYMENT_STATUS_READ, got %v", az.actions)
	}
	// No principal header: 401.
	w := doRequestAs(r, http.MethodPost, "/bnk07/settlement-aliases/lookup",
		domain.SettlementAliasLookupRequest{LegalEntityID: testLegalEntity, Reference: "ref"}, testTenant, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no principal: %d", w.Code)
	}
	// Denied: 403 and nothing leaks.
	rd := newTestRouter(newStubStore(), &stubAuthz{deny: true})
	if code, _ := lookupAlias(t, rd, testLegalEntity, "ref"); code != http.StatusForbidden {
		t.Fatalf("denied: %d", code)
	}
}
