package ar10

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/accounts-receivable-svc/internal/kit"
)

// TestHTTPGateway_PrepareSendsExactAmountText is tracker PY-07: the refund amount reaches
// payment-initiation-adapter-svc as the exact decimal text, a JSON string, so a value a float64
// cannot hold (this one has 18 significant digits) arrives with every digit.
func TestHTTPGateway_PrepareSendsExactAmountText(t *testing.T) {
	var raw map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		require.NoError(t, json.Unmarshal(b, &raw))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"AttemptID":"att-1","Status":"PREPARED"}`))
	}))
	defer srv.Close()

	g := NewHTTPGateway(srv.URL, srv.URL)
	_, err := g.PrepareAttempt(context.Background(), kit.Caller{TenantID: "t1", PrincipalID: "p1", LegalEntityID: "e"},
		PrepareInput{LegalEntityID: "e", IdempotencyKey: "k", Amount: kit.MustAmount("99999999999999.9999"), Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, `"99999999999999.9999"`, string(raw["Amount"]))
}

// TestHTTPGateway_PrepareNamesTheApprovedRefund is tracker PY-01: the adapter is told which refund authorized the attempt and
// its approved binding hash, so it can re-read the refund and bind the attempt to the approved subject.
func TestHTTPGateway_PrepareNamesTheApprovedRefund(t *testing.T) {
	var raw map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		require.NoError(t, json.Unmarshal(b, &raw))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"AttemptID":"att-1","Status":"PREPARED"}`))
	}))
	defer srv.Close()

	g := NewHTTPGateway(srv.URL, srv.URL)
	_, err := g.PrepareAttempt(context.Background(), kit.Caller{TenantID: "t1", PrincipalID: "p1", LegalEntityID: "e"},
		PrepareInput{LegalEntityID: "e", SourceReference: "rf-1", IdempotencyKey: "k", Amount: kit.MustAmount("10"), Currency: "USD", ApprovedHash: "sha256:abc"})
	require.NoError(t, err)
	require.Equal(t, `"ACCOUNTS_RECEIVABLE_SVC"`, string(raw["AuthorizationSource"]))
	require.Equal(t, `"rf-1"`, string(raw["AuthorizationID"]))
	require.Equal(t, `"sha256:abc"`, string(raw["AuthorizationFingerprint"]))
}
