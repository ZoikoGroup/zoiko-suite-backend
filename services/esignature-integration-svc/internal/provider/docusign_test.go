package provider

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeDocuSign serves /oauth/token and /v2.1/accounts/{id}/envelopes the way
// DocuSign does, verifying the JWT assertion against the public key.
func fakeDocuSign(t *testing.T, key *rsa.PrivateKey, envelopeStatus int) (*httptest.Server, *int32, *map[string]any) {
	t.Helper()
	var tokenCalls int32
	sent := map[string]any{}
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&tokenCalls, 1)
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			http.Error(w, `{"error":"unsupported_grant_type"}`, 400)
			return
		}
		parts := strings.Split(r.Form.Get("assertion"), ".")
		if len(parts) != 3 {
			http.Error(w, `{"error":"invalid_grant"}`, 400)
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
			http.Error(w, `{"error":"invalid_grant","error_description":"bad signature"}`, 400)
			return
		}
		var claims map[string]any
		b, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(b, &claims)
		if claims["iss"] != "ik-1" || claims["sub"] != "user-1" || claims["scope"] != "signature impersonation" {
			http.Error(w, `{"error":"invalid_grant","error_description":"claims"}`, 400)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok-1","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("/restapi/v2.1/accounts/acct-1/envelopes", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			http.Error(w, `{"errorCode":"AUTHORIZATION_INVALID_TOKEN","message":"bad token"}`, 401)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&sent)
		if envelopeStatus != 201 {
			w.WriteHeader(envelopeStatus)
			_, _ = w.Write([]byte(`{"errorCode":"INVALID_EMAIL_ADDRESS_FOR_RECIPIENT","message":"The email address for the recipient is invalid."}`))
			return
		}
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"envelopeId":"ds-env-123","status":"sent"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &tokenCalls, &sent
}

func newTestDocuSign(t *testing.T, srv *httptest.Server, key *rsa.PrivateKey) *DocuSign {
	t.Helper()
	d, err := NewDocuSign(DocuSignConfig{
		IntegrationKey: "ik-1", UserID: "user-1", AccountID: "acct-1", PrivateKey: key,
		AuthHost: "account-d.docusign.com", BaseURL: srv.URL + "/restapi", HTTPClient: srv.Client(),
		tokenURL: srv.URL + "/oauth/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDocuSign_SendReturnsDocuSignEnvelopeID(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	srv, tokenCalls, sent := fakeDocuSign(t, key, 201)
	d := newTestDocuSign(t, srv, key)

	req := SendRequest{TenantID: "t-1", EnvelopeID: "env-1", DocumentTitle: "MSA", SignerEmail: "a@example.com", SignerName: "A"}
	res, err := d.Send(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExternalRef != "ds-env-123" {
		t.Fatalf("external ref = %q", res.ExternalRef)
	}
	body := *sent
	if body["status"] != "sent" {
		t.Fatalf("envelope must be created with status sent, got %v", body["status"])
	}
	signers := body["recipients"].(map[string]any)["signers"].([]any)
	if s := signers[0].(map[string]any); s["email"] != "a@example.com" || s["name"] != "A" {
		t.Fatalf("signer = %v", s)
	}
	// The token is cached for the second send.
	if _, err := d.Send(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(tokenCalls); n != 1 {
		t.Fatalf("token requested %d times, want 1", n)
	}
}

func TestDocuSign_ProviderRefusalIsAnErrorNotASend(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	srv, _, _ := fakeDocuSign(t, key, 400)
	d := newTestDocuSign(t, srv, key)
	_, err := d.Send(context.Background(), SendRequest{EnvelopeID: "e", DocumentTitle: "MSA", SignerEmail: "bad"})
	if err == nil || !strings.Contains(err.Error(), "INVALID_EMAIL_ADDRESS_FOR_RECIPIENT") {
		t.Fatalf("want DocuSign's refusal, got %v", err)
	}
}

func TestDocuSign_WrongKeyIsRefusedAtTokenGrant(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	srv, _, _ := fakeDocuSign(t, key, 201)
	d := newTestDocuSign(t, srv, other)
	_, err := d.Send(context.Background(), SendRequest{EnvelopeID: "e", DocumentTitle: "MSA", SignerEmail: "a@example.com"})
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("want invalid_grant, got %v", err)
	}
}

func TestParseRSAPrivateKey_PKCS1AndPKCS8(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	p1 := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	der8, _ := x509.MarshalPKCS8PrivateKey(key)
	p8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der8})
	for name, p := range map[string][]byte{"pkcs1": p1, "pkcs8": p8} {
		if k, err := ParseRSAPrivateKey(p); err != nil || k.N.Cmp(key.N) != 0 {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := ParseRSAPrivateKey([]byte("not pem")); err == nil {
		t.Fatal("non-PEM must be refused")
	}
}

func TestBuild_DocuSignFromEnv(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	t.Setenv("DOCUSIGN_INTEGRATION_KEY", "ik-1")
	t.Setenv("DOCUSIGN_USER_ID", "user-1")
	t.Setenv("DOCUSIGN_ACCOUNT_ID", "acct-1")
	t.Setenv("DOCUSIGN_PRIVATE_KEY_FILE", "")
	t.Setenv("DOCUSIGN_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))
	r, err := Build("DOCUSIGN")
	if err != nil {
		t.Fatal(err)
	}
	if a, err := r.Resolve("docusign"); err != nil || a.Name() != "DOCUSIGN" {
		t.Fatalf("resolve: %v %v", a, err)
	}
}
