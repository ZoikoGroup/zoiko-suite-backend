package handler_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/payable-open-item-svc/internal/domain"
)

// Tracker ID-06: a repeat of the same create returns the existing payable (200, nothing published again); the same
// source with different details is 409 and does not reveal the existing payable.

func replayReq() domain.CreatePayableRequest {
	return domain.CreatePayableRequest{
		LegalEntityID: testLegalEntity, SourceType: domain.SourceSupplierInvoice, SourceReference: "INV-ID06",
		PayeeRef: "vendor-1", OriginalAmount: 300, Currency: "USD",
		DueDate: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}
}

func postPayable(r http.Handler, req domain.CreatePayableRequest, tenant string) (int, *domain.PayableOpenItem, http.Header, string) {
	w := doRequest(r, http.MethodPost, "/ap08/payables/", req, tenant)
	var p domain.PayableOpenItem
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return w.Code, &p, w.Header(), w.Body.String()
}

func TestCreatePayable_RetryReturnsExistingWithoutRepublishing(t *testing.T) {
	st, pub := newStubStore(), &stubPublisher{}
	r := newTestRouter(st, pub, &stubAuthz{})
	code, first, hdr, body := postPayable(r, replayReq(), testTenant)
	if code != http.StatusCreated || hdr.Get("Idempotent-Replay") != "" {
		t.Fatalf("first: expected 201 and no replay header, got %d: %s", code, body)
	}
	for i := 0; i < 2; i++ {
		code, again, hdr, body := postPayable(r, replayReq(), testTenant)
		if code != http.StatusOK || again.PayableID != first.PayableID || hdr.Get("Idempotent-Replay") != "true" {
			t.Fatalf("retry %d: expected 200 replay of %s, got %d: %s", i, first.PayableID, code, body)
		}
	}
	if len(st.payables) != 1 || pub.calls != 1 {
		t.Fatalf("expected 1 payable and 1 publish, got %d and %d", len(st.payables), pub.calls)
	}
}

func TestCreatePayable_SameSourceDifferentDetailsConflicts(t *testing.T) {
	changes := map[string]func(*domain.CreatePayableRequest){
		"amount by one cent": func(q *domain.CreatePayableRequest) { q.OriginalAmount = 300.01 },
		"payee":              func(q *domain.CreatePayableRequest) { q.PayeeRef = "vendor-2" },
		"currency":           func(q *domain.CreatePayableRequest) { q.Currency = "EUR" },
		"due date":           func(q *domain.CreatePayableRequest) { q.DueDate = q.DueDate.Add(24 * time.Hour) },
		"legal entity":       func(q *domain.CreatePayableRequest) { q.LegalEntityID = "le-ap08-2" },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			st, pub := newStubStore(), &stubPublisher{}
			r := newTestRouter(st, pub, &stubAuthz{})
			_, first, _, _ := postPayable(r, replayReq(), testTenant)
			req := replayReq()
			change(&req)
			code, _, _, body := postPayable(r, req, testTenant)
			if code != http.StatusConflict {
				t.Fatalf("expected 409, got %d: %s", code, body)
			}
			if strings.Contains(body, first.PayableID) {
				t.Fatalf("the 409 revealed the existing payable: %s", body)
			}
			if len(st.payables) != 1 || pub.calls != 1 {
				t.Fatalf("a conflict must not create or publish: %d payables, %d publishes", len(st.payables), pub.calls)
			}
		})
	}
}

// The amount is stored as NUMERIC(18,2): a value that rounds to the same cent is the same request.
func TestCreatePayable_SubCentDifferenceIsTheSameRequest(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubPublisher{}, &stubAuthz{})
	postPayable(r, replayReq(), testTenant)
	req := replayReq()
	req.OriginalAmount = 300.004
	if code, _, _, body := postPayable(r, req, testTenant); code != http.StatusOK {
		t.Fatalf("expected 200 replay, got %d: %s", code, body)
	}
}

func TestCreatePayable_SourceIsScopedToTenant(t *testing.T) {
	st := newStubStore()
	r := newTestRouter(st, &stubPublisher{}, &stubAuthz{})
	_, a, _, _ := postPayable(r, replayReq(), testTenant)
	code, b, _, body := postPayable(r, replayReq(), "tenant-ap08-2")
	if code != http.StatusCreated || a.PayableID == b.PayableID {
		t.Fatalf("another tenant's same source must create its own payable, got %d: %s", code, body)
	}
}

func TestCreatePayable_NoTenantRejected(t *testing.T) {
	st := newStubStore()
	r := newTestRouter(st, &stubPublisher{}, &stubAuthz{})
	if code, _, _, body := postPayable(r, replayReq(), ""); code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", code, body)
	}
	if len(st.payables) != 0 {
		t.Fatalf("a tenantless payable was created")
	}
}
