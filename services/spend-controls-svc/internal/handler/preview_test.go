package handler_test

import (
	"net/http"
	"testing"
)

// A preview reports the decision a real check would make and records nothing:
// the budget it looked at is still untouched afterwards.
func TestPreviewCheck_DecidesWithoutRecording(t *testing.T) {
	s := newStubStore()
	pub := &stubPublisher{}
	r := newRouter(s, pub, &stubAuthZ{})
	if rr := doReq(r, http.MethodPost, "/v1/spend-policies/", policyBody(1000, "MONTHLY", "USD"), "admin-1"); rr.Code != http.StatusCreated {
		t.Fatalf("policy setup failed: %s", rr.Body.String())
	}
	body := func(amount float64) map[string]any {
		return map[string]any{"legal_entity_id": "le-us", "category": "PROCUREMENT", "amount": amount, "currency_code": "USD"}
	}

	blocked := decodeCheck(t, doReq(r, http.MethodPost, "/v1/spend-checks/preview", body(5000), "principal-1"))
	if blocked.DecisionOutcome != "BLOCKED" || blocked.ThresholdAmount != 1000 || blocked.ProjectedTotal != 5000 {
		t.Fatalf("expected BLOCKED against 1000 with projected 5000, got %+v", blocked)
	}
	if blocked.ConsumptionID != "" {
		t.Error("a preview must not record a consumption")
	}
	if pub.breached != 0 || pub.blocked != 0 {
		t.Error("a preview must not emit breach events")
	}

	// Previewing an amount that would be allowed must not eat the budget either.
	for i := 0; i < 3; i++ {
		ok := decodeCheck(t, doReq(r, http.MethodPost, "/v1/spend-checks/preview", body(800), "principal-1"))
		if ok.DecisionOutcome != "ALLOWED" || ok.PriorConsumption != 0 {
			t.Fatalf("preview %d: expected ALLOWED with nothing consumed, got %+v", i, ok)
		}
	}
	if len(s.consumptions) != 0 {
		t.Fatalf("previews recorded %d consumptions", len(s.consumptions))
	}
}

func TestPreviewCheck_RequiresNoCorrelationButValidatesInput(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rr := doReq(r, http.MethodPost, "/v1/spend-checks/preview", map[string]any{"legal_entity_id": "le-us", "category": "X", "amount": 0, "currency_code": "USD"}, "principal-1")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a zero amount, got %d", rr.Code)
	}
}
