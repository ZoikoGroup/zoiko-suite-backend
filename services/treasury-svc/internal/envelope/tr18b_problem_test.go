package envelope

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TR-18b (B52): a refused envelope is a problem document like every other
// treasury refusal, with its violations still structured.
func TestAnEnvelopeRefusalIsAProblem(t *testing.T) {
	reached := false
	h := MiddlewareWithMode(ServicePolicy(), ModeStrict, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/transfers", nil)
	req.Header.Set(HeaderRequestID, "req-9")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if reached {
		t.Fatal("the refused request reached the handler")
	}
	if rr.Code < 400 || rr.Header().Get("Content-Type") != "application/problem+json" || rr.Header().Get("X-Envelope-Contract") != "violated" {
		t.Fatalf("%d %v", rr.Code, rr.Header())
	}
	var body struct {
		Type       string      `json:"type"`
		Status     int         `json:"status"`
		Code       string      `json:"code"`
		Error      string      `json:"error"`
		Detail     string      `json:"detail"`
		RequestID  string      `json:"request_id"`
		Service    string      `json:"service"`
		Violations []Violation `json:"violations"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != "envelope_incomplete" || body.Error != "envelope_incomplete" || body.Status != rr.Code ||
		body.Type != "https://api.zoikosuite.com/problems/envelope-incomplete" || body.Detail == "" ||
		body.RequestID != "req-9" || body.Service != "treasury-svc" || len(body.Violations) == 0 || body.Violations[0].Header == "" {
		t.Fatalf("body %s", rr.Body.String())
	}
}
