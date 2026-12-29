package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/provider"
)

// checkingProvider is a TEST-ONLY adapter that can also report status.
type checkingProvider struct {
	testProvider
	status string
	err    error
}

func (p *checkingProvider) Status(_ context.Context, ref string) (string, error) {
	if p.err != nil {
		return "", p.err
	}
	return p.status, nil
}

func sendEnvelope(t *testing.T, p *checkingProvider) (http.Handler, domain.SignatureEnvelope) {
	t.Helper()
	r, _, _ := newRouterWith(t, provider.NewRegistry(p))
	w := doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", envelopeReq)
	if w.Code != http.StatusCreated {
		t.Fatalf("send: %d %s", w.Code, w.Body.String())
	}
	var env domain.SignatureEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return r, env
}

// A caller may not record SIGNED while the provider reports only SENT.
func TestUpdateStatus_ClaimAheadOfProviderIsRefused(t *testing.T) {
	p := &checkingProvider{testProvider: testProvider{name: domain.ProviderDocuSign}, status: domain.EnvelopeSent}
	r, env := sendEnvelope(t, p)
	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/status", "tenant-a",
		domain.UpdateStatusRequest{Status: domain.EnvelopeSigned, ExternalRef: "forged"})
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d %s", w.Code, w.Body.String())
	}
}

// When the provider reports SIGNED, the status is recorded and the provider
// reference is kept, not replaced by the caller's.
func TestUpdateStatus_ClaimBackedByProviderIsRecorded(t *testing.T) {
	p := &checkingProvider{testProvider: testProvider{name: domain.ProviderDocuSign}, status: domain.EnvelopeSigned}
	r, env := sendEnvelope(t, p)
	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/status", "tenant-a",
		domain.UpdateStatusRequest{Status: domain.EnvelopeSigned, ExternalRef: "forged"})
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %s", w.Code, w.Body.String())
	}
	var got domain.SignatureEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.Status != domain.EnvelopeSigned || got.ExternalRef != env.ExternalRef {
		t.Fatalf("got status %s ref %q, want SIGNED ref %q", got.Status, got.ExternalRef, env.ExternalRef)
	}
}

// If the provider cannot be asked, nothing is recorded.
func TestUpdateStatus_ProviderUnavailableRecordsNothing(t *testing.T) {
	p := &checkingProvider{testProvider: testProvider{name: domain.ProviderDocuSign}, err: errors.New("down")}
	r, env := sendEnvelope(t, p)
	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/status", "tenant-a",
		domain.UpdateStatusRequest{Status: domain.EnvelopeDelivered})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("want 502, got %d %s", w.Code, w.Body.String())
	}
}
