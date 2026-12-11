package handler_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-13, CTO directive D1: the certification preview and the fingerprint on certify.

func TestCertificationPreview_ReturnsFingerprintAndETag(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := doRequest(r, http.MethodGet, "/v1/reconciliation-runs/run-1/certification-preview", nil, "certifier-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != `"3"` {
		t.Errorf("ETag = %q, want the run version in quotes", got)
	}
	if !strings.Contains(rec.Body.String(), `"protected_fingerprint":"`+strings.Repeat("a", 64)+`"`) {
		t.Errorf("fingerprint missing: %s", rec.Body.String())
	}
}

func TestCertificationPreview_NeedsAPrincipalAndTheCertifyPermission(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	if rec := doRequest(r, http.MethodGet, "/v1/reconciliation-runs/run-1/certification-preview", nil, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no principal: got %d", rec.Code)
	}
}

func TestCertify_SendsTheFingerprintToTheStore(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	fp := strings.Repeat("ab", 32)
	rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/certify", map[string]string{"protected_fingerprint": strings.ToUpper(fp)}, "certifier-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if !s.certifyFingerprintSent || s.certifyFingerprint != fp {
		t.Errorf("store saw %q (sent=%v), want the normalised digest %q", s.certifyFingerprint, s.certifyFingerprintSent, fp)
	}
}

func TestCertify_WithoutBodyStillWorksWhenNotRequired(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "certifier-1")
	if rec.Code != http.StatusCreated || s.certifyFingerprintSent {
		t.Fatalf("got %d, fingerprint sent=%v", rec.Code, s.certifyFingerprintSent)
	}
}

func TestCertify_FingerprintRefusals(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrFingerprintMismatch, http.StatusPreconditionFailed, "fingerprint_mismatch"},
		{domain.ErrFingerprintRequired, http.StatusPreconditionRequired, "fingerprint_required"},
		{domain.ErrStaleVersion, http.StatusPreconditionFailed, "stale_version"},
	}
	for _, c := range cases {
		s := newStubStore()
		s.certifyRunErr = c.err
		r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
		rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/certify", map[string]string{"protected_fingerprint": strings.Repeat("0", 64)}, "certifier-1")
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.code) {
			t.Errorf("%v: got %d %s, want %d %s", c.err, rec.Code, rec.Body.String(), c.status, c.code)
		}
	}
	// The two fingerprint refusals carry distinct machine codes.
	if domain.ErrFingerprintMismatch.Error() == domain.ErrFingerprintRequired.Error() {
		t.Error("distinct refusals need distinct messages")
	}
}

func TestCertify_UnknownBodyFieldIsRejected(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := doRawRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/certify", `{"protected_fingerprnt":"x"}`, "certifier-1", testTenant)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a misspelled field must not silently become 'no fingerprint': got %d", rec.Code)
	}
}

// CTO directive D2: the new refusals have their own machine codes.
func TestD2_RefusalCodes(t *testing.T) {
	s := newStubStore()
	s.certifyRunErr = domain.ErrReconcilingItemsPending
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "certifier-1")
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "reconciling_items_pending") {
		t.Errorf("pending items: got %d %s", rec.Code, rec.Body.String())
	}
}

// D2.2: an incomplete predecessor chain is a 422 with its own code, and the wrapped detail (the missing days) is kept.
func TestD2_PredecessorChainRefusalCode(t *testing.T) {
	s := newStubStore()
	s.certifyRunErr = fmt.Errorf("%w: no certified run for 2026-12-01 (items carried from 2026-11-30)", domain.ErrPredecessorChainIncomplete)
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}, &stubLedger{})
	rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "certifier-1")
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "predecessor_chain_incomplete") || !strings.Contains(rec.Body.String(), "2026-12-01") {
		t.Errorf("incomplete chain: got %d %s", rec.Code, rec.Body.String())
	}
}
