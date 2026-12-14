package signing

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// GCPKMS is a Cloud KMS REST client authenticated as the workload's service account through the metadata server (GKE
// Workload Identity), the same client identity-context-svc signs tokens with. No credential is held in configuration.
type GCPKMS struct {
	Endpoint     string // default https://cloudkms.googleapis.com/v1/
	MetadataHost string // default metadata.google.internal
	HTTP         *http.Client

	mu    sync.Mutex
	token string
	until time.Time
}

// NewGCPKMS builds the client.
func NewGCPKMS() *GCPKMS {
	return &GCPKMS{Endpoint: "https://cloudkms.googleapis.com/v1/", MetadataHost: "metadata.google.internal",
		HTTP: &http.Client{Timeout: 10 * time.Second}}
}

func (g *GCPKMS) accessToken(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token != "" && time.Now().Before(g.until) {
		return g.token, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://"+g.MetadataHost+"/computeMetadata/v1/instance/service-accounts/default/token", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token: status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.AccessToken == "" {
		return "", errors.New("metadata token: no access_token")
	}
	g.token = out.AccessToken
	g.until = time.Now().Add(time.Duration(out.ExpiresIn)*time.Second - time.Minute)
	return g.token, nil
}

func (g *GCPKMS) call(ctx context.Context, method, url string, body, out any) error {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return err
	}
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cloud kms: status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// PublicKey implements KMSClient.
func (g *GCPKMS) PublicKey(ctx context.Context, name string) (string, string, error) {
	var out struct {
		Pem       string `json:"pem"`
		Algorithm string `json:"algorithm"`
	}
	if err := g.call(ctx, http.MethodGet, g.Endpoint+name+"/publicKey", nil, &out); err != nil {
		return "", "", err
	}
	return out.Pem, out.Algorithm, nil
}

// AsymmetricSign implements KMSClient: signs a SHA-256 digest; for an EC key the result is ASN.1 DER.
func (g *GCPKMS) AsymmetricSign(ctx context.Context, name string, digest []byte) ([]byte, error) {
	var out struct {
		Signature string `json:"signature"`
	}
	body := map[string]any{"digest": map[string]string{"sha256": base64.StdEncoding.EncodeToString(digest)}}
	if err := g.call(ctx, http.MethodPost, g.Endpoint+name+":asymmetricSign", body, &out); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(out.Signature)
}
