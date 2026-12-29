package provideradapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"
)

// TestPrepare_SendsExactAmountText is tracker PY-07: the amount reaches BNK-06 as the exact decimal
// text, a JSON string, so a value a float64 cannot hold arrives with every digit.
func TestPrepare_SendsExactAmountText(t *testing.T) {
	var raw map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Errorf("body is not JSON: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"AttemptID":"att-1","Status":"PREPARED"}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, zap.NewNop())
	if _, err := c.Prepare(context.Background(), "t1", "p1", PrepareRequest{Amount: "9999999999999999.99", Currency: "USD"}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := string(raw["Amount"]); got != `"9999999999999999.99"` {
		t.Fatalf("Amount on the wire = %s; want the exact text as a JSON string", got)
	}
}
