package handler_test

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/authorization-svc/internal/handler"
	"zoiko.io/authorization-svc/internal/siem"
)

// A probe is one of several alternatives a verified caller tries in turn
// (governance-decision-log-svc: the decision's entity, then the platform
// scope). Its DENY is recorded but not relayed to the governance ledger, so a
// read the next alternative permits leaves no false refusal there
// (walkthrough F1, 15 Dec 2026). The flag counts only from a workload the
// mTLS handshake verified and that is on the probe allow-list.

func probeRouter(s *stubStore) chi.Router {
	r := chi.NewRouter()
	h := handler.New(s, &stubPublisher{}, &stubValidator{}, siem.New("", "authorization-svc", zap.NewNop()), "platform-scope-entity", false, zap.NewNop())
	h.SetProbeWorkloads([]string{"governance-decision-log-svc"})
	handler.RegisterRoutes(r, h)
	return r
}

// probeAuthorize sends one /v1/authorize; cn, when set, is the Subject CN of a
// client certificate the TLS handshake verified.
func probeAuthorize(t *testing.T, r chi.Router, cn, body string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/authorize", bytes.NewBufferString(body))
	req.Header.Set("X-Tenant-Id", testTenant)
	if cn != "" {
		req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Subject: pkix.Name{CommonName: cn}}}}}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

const deniedRead = `{"principal_id":"p-reader","legal_entity_id":"11111111-1111-4111-8111-aaaaaaaaaaa1","action_type":"GOVERNANCE_DECISION_READ"%s}`

func TestAuthorize_Probe_FromTheVerifiedLedgerIsNotRelayed(t *testing.T) {
	s := &stubStore{} // no grant: DENY
	if code := probeAuthorize(t, probeRouter(s), "governance-decision-log-svc", probeBody(deniedRead, `,"probe":true`)); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if !s.recordedParams.SkipLedgerRelay {
		t.Fatal("a verified probe's DENY was queued for the ledger: a read the platform scope then permits leaves a false refusal there")
	}
	if s.recordedParams.Outcome == "" {
		t.Fatal("the probe was not recorded in access_decision_log")
	}
}

func TestAuthorize_Probe_IsIgnoredWithoutAVerifiedCertificate(t *testing.T) {
	s := &stubStore{}
	probeAuthorize(t, probeRouter(s), "", probeBody(deniedRead, `,"probe":true`))
	if s.recordedParams.SkipLedgerRelay {
		t.Fatal("a probe flag on the plaintext port kept a DENY out of the ledger: anyone could hide a refusal")
	}
}

func TestAuthorize_Probe_IsIgnoredFromAWorkloadNotOnTheList(t *testing.T) {
	s := &stubStore{}
	probeAuthorize(t, probeRouter(s), "payroll-svc", probeBody(deniedRead, `,"probe":true`))
	if s.recordedParams.SkipLedgerRelay {
		t.Fatal("a probe flag from an unlisted workload kept a DENY out of the ledger")
	}
}

func TestAuthorize_WithoutProbe_TheDenialIsRelayed(t *testing.T) {
	s := &stubStore{}
	probeAuthorize(t, probeRouter(s), "governance-decision-log-svc", probeBody(deniedRead, ""))
	if s.recordedParams.SkipLedgerRelay {
		t.Fatal("the caller's last alternative (no probe flag) must reach the ledger")
	}
}

func probeBody(format, arg string) string {
	return string(bytes.Replace([]byte(format), []byte("%s"), []byte(arg), 1))
}
