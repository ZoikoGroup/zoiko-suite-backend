package handler_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/payment-proposal-svc/internal/domain"
)

// Tracker ID-05: CreateProposal under an Idempotency-Key. A lost response followed by a retry must return the first proposal,
// not create a second DRAFT, and must not announce ProposalCreated twice.

func idemCreateRequest() domain.CreateProposalRequest {
	return domain.CreateProposalRequest{
		LegalEntityID: testLegalEntity, PayingBankAccountRef: "bank-acct-1", Currency: "USD",
		PaymentDate: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC), PaymentMethod: "ACH",
	}
}

func postCreate(r http.Handler, body interface{}, tenantID, key string) (int, *domain.PaymentProposal, http.Header, string) {
	w := doRequestHeaders(r, http.MethodPost, "/ap09/proposals/", body, tenantID, testPreparer, map[string]string{"Idempotency-Key": key})
	var p domain.PaymentProposal
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return w.Code, &p, w.Header(), w.Body.String()
}

func TestCreateProposal_IdempotencyKeyRequired(t *testing.T) {
	for name, key := range map[string]string{
		"missing":    "",
		"blank":      "   ",
		"over limit": strings.Repeat("k", 256),
	} {
		t.Run(name, func(t *testing.T) {
			st, pub := newStubStore(), &stubPublisher{}
			r := newTestRouter(st, pub, &stubAuthz{}, newStubPayables(), newStubSupplier(), &stubTax{})
			code, _, _, body := postCreate(r, idemCreateRequest(), testTenant, key)
			if code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", code, body)
			}
			if len(st.proposals) != 0 || pub.calls != 0 {
				t.Fatalf("a rejected request must not create or publish: proposals=%d publishes=%d", len(st.proposals), pub.calls)
			}
		})
	}
}

func TestCreateProposal_KeyAtLimitAccepted(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{}, newStubPayables(), newStubSupplier(), &stubTax{})
	if code, _, _, body := postCreate(r, idemCreateRequest(), testTenant, strings.Repeat("k", 255)); code != http.StatusCreated {
		t.Fatalf("a 255-character key is valid: expected 201, got %d: %s", code, body)
	}
}

func TestCreateProposal_RetryReplaysFirstProposal(t *testing.T) {
	st, pub := newStubStore(), &stubPublisher{}
	r := newTestRouter(st, pub, &stubAuthz{}, newStubPayables(), newStubSupplier(), &stubTax{})

	code, first, hdr, body := postCreate(r, idemCreateRequest(), testTenant, "retry-key-1")
	if code != http.StatusCreated || first.ProposalID == "" {
		t.Fatalf("first attempt: expected 201 with an id, got %d: %s", code, body)
	}
	if hdr.Get("Idempotent-Replay") != "" {
		t.Fatalf("a first attempt is not a replay")
	}

	// The same request again, twice (the client may retry more than once).
	for i := 0; i < 2; i++ {
		code, again, hdr, body := postCreate(r, idemCreateRequest(), testTenant, "retry-key-1")
		if code != http.StatusOK {
			t.Fatalf("retry %d: expected 200 replay, got %d: %s", i, code, body)
		}
		if again.ProposalID != first.ProposalID {
			t.Fatalf("retry %d returned proposal %s, want the first one %s", i, again.ProposalID, first.ProposalID)
		}
		if hdr.Get("Idempotent-Replay") != "true" {
			t.Fatalf("retry %d: expected Idempotent-Replay: true", i)
		}
	}
	if len(st.proposals) != 1 {
		t.Fatalf("expected exactly 1 proposal after retries, got %d", len(st.proposals))
	}
	if pub.calls != 1 {
		t.Fatalf("ProposalCreated must be published once, got %d publishes", pub.calls)
	}
	if n := len(st.events[first.ProposalID]); n != 1 {
		t.Fatalf("expected 1 created event in the proposal's history, got %d", n)
	}
}

func TestCreateProposal_SameKeyDifferentBodyConflicts(t *testing.T) {
	st, pub := newStubStore(), &stubPublisher{}
	r := newTestRouter(st, pub, &stubAuthz{}, newStubPayables(), newStubSupplier(), &stubTax{})
	if code, _, _, body := postCreate(r, idemCreateRequest(), testTenant, "reused-key"); code != http.StatusCreated {
		t.Fatalf("first attempt: expected 201, got %d: %s", code, body)
	}

	changes := map[string]func(*domain.CreateProposalRequest){
		"payment method": func(q *domain.CreateProposalRequest) { q.PaymentMethod = "WIRE" },
		"payment date":   func(q *domain.CreateProposalRequest) { q.PaymentDate = q.PaymentDate.Add(24 * time.Hour) },
		"bank account":   func(q *domain.CreateProposalRequest) { q.PayingBankAccountRef = "bank-acct-2" },
		"currency":       func(q *domain.CreateProposalRequest) { q.Currency = "EUR" },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			req := idemCreateRequest()
			change(&req)
			if code, _, _, body := postCreate(r, req, testTenant, "reused-key"); code != http.StatusConflict {
				t.Fatalf("expected 409, got %d: %s", code, body)
			}
		})
	}
	if len(st.proposals) != 1 || pub.calls != 1 {
		t.Fatalf("conflicts must not create or publish: proposals=%d publishes=%d", len(st.proposals), pub.calls)
	}
}

func TestCreateProposal_KeyIsScopedToTenant(t *testing.T) {
	st := newStubStore()
	r := newTestRouter(st, &stubPublisher{}, &stubAuthz{}, newStubPayables(), newStubSupplier(), &stubTax{})
	_, a, _, _ := postCreate(r, idemCreateRequest(), testTenant, "shared-key-text")
	code, b, _, body := postCreate(r, idemCreateRequest(), "tenant-ap09-2", "shared-key-text")
	if code != http.StatusCreated {
		t.Fatalf("another tenant's first use of the same key text must create, got %d: %s", code, body)
	}
	if a.ProposalID == b.ProposalID {
		t.Fatalf("another tenant was handed tenant 1's proposal %s", a.ProposalID)
	}
}

func TestCreateProposal_NoTenantRejected(t *testing.T) {
	st := newStubStore()
	r := newTestRouter(st, &stubPublisher{}, &stubAuthz{}, newStubPayables(), newStubSupplier(), &stubTax{})
	if code, _, _, body := postCreate(r, idemCreateRequest(), "", "no-tenant-key"); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without a verified tenant, got %d: %s", code, body)
	}
	if len(st.proposals) != 0 {
		t.Fatalf("a tenantless proposal was created")
	}
}

// A replay is still authorized: a caller who may not create proposals cannot read one back by guessing a used key.
func TestCreateProposal_ReplayStillRequiresAuthorization(t *testing.T) {
	st, az := newStubStore(), &stubAuthz{}
	r := newTestRouter(st, &stubPublisher{}, az, newStubPayables(), newStubSupplier(), &stubTax{})
	if code, _, _, body := postCreate(r, idemCreateRequest(), testTenant, "authz-key"); code != http.StatusCreated {
		t.Fatalf("first attempt: expected 201, got %d: %s", code, body)
	}
	az.deny = true
	if code, _, _, body := postCreate(r, idemCreateRequest(), testTenant, "authz-key"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for an unauthorized replay, got %d: %s", code, body)
	}
}
