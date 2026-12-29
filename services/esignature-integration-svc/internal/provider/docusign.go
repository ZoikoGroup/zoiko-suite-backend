package provider

// DocuSign eSignature adapter: OAuth JWT grant (RS256) for an access token,
// then POST /v2.1/accounts/{accountId}/envelopes with status "sent", so the
// envelope is only reported SENT once DocuSign has accepted it and returned
// its own envelopeId (stored as the envelope's external_ref).
//
// Configuration (all required when DOCUSIGN is listed in ESIGN_PROVIDERS;
// a missing value fails startup instead of degrading to a fake send):
//
//	DOCUSIGN_INTEGRATION_KEY   the app's integration key (client id)
//	DOCUSIGN_USER_ID           the API user (GUID) the app impersonates
//	DOCUSIGN_ACCOUNT_ID        the API account id (GUID)
//	DOCUSIGN_PRIVATE_KEY_FILE  path to the RSA private key (PEM, PKCS#1 or #8)
//	  or DOCUSIGN_PRIVATE_KEY  the PEM itself
//
// Optional, defaulting to DocuSign's developer sandbox:
//
//	DOCUSIGN_AUTH_HOST  account-d.docusign.com  (production: account.docusign.com)
//	DOCUSIGN_BASE_URL   https://demo.docusign.net/restapi
//
// The impersonated user must have granted consent once (scope
// "signature impersonation"); until then the token call fails with
// consent_required, which Send reports as an error (no envelope is SENT).

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// DocuSignConfig holds the adapter's settings.
type DocuSignConfig struct {
	IntegrationKey string
	UserID         string
	AccountID      string
	PrivateKey     *rsa.PrivateKey
	AuthHost       string // host only, e.g. account-d.docusign.com
	BaseURL        string // e.g. https://demo.docusign.net/restapi
	HTTPClient     *http.Client
	// tokenURL overrides https://{AuthHost}/oauth/token (tests only).
	tokenURL string
}

// DocuSign is the adapter.
type DocuSign struct {
	cfg DocuSignConfig

	mu      sync.Mutex
	token   string
	expires time.Time
}

func init() {
	builtin["DOCUSIGN"] = func() (Adapter, error) { return NewDocuSignFromEnv() }
}

// NewDocuSignFromEnv builds the adapter from DOCUSIGN_* variables.
func NewDocuSignFromEnv() (*DocuSign, error) {
	cfg := DocuSignConfig{
		IntegrationKey: strings.TrimSpace(os.Getenv("DOCUSIGN_INTEGRATION_KEY")),
		UserID:         strings.TrimSpace(os.Getenv("DOCUSIGN_USER_ID")),
		AccountID:      strings.TrimSpace(os.Getenv("DOCUSIGN_ACCOUNT_ID")),
		AuthHost:       strings.TrimSpace(os.Getenv("DOCUSIGN_AUTH_HOST")),
		BaseURL:        strings.TrimSpace(os.Getenv("DOCUSIGN_BASE_URL")),
	}
	var missing []string
	for name, v := range map[string]string{
		"DOCUSIGN_INTEGRATION_KEY": cfg.IntegrationKey,
		"DOCUSIGN_USER_ID":         cfg.UserID,
		"DOCUSIGN_ACCOUNT_ID":      cfg.AccountID,
	} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	pemData := os.Getenv("DOCUSIGN_PRIVATE_KEY")
	if pemData == "" {
		if path := strings.TrimSpace(os.Getenv("DOCUSIGN_PRIVATE_KEY_FILE")); path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read DOCUSIGN_PRIVATE_KEY_FILE: %w", err)
			}
			pemData = string(b)
		} else {
			missing = append(missing, "DOCUSIGN_PRIVATE_KEY_FILE (or DOCUSIGN_PRIVATE_KEY)")
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	key, err := ParseRSAPrivateKey([]byte(pemData))
	if err != nil {
		return nil, err
	}
	cfg.PrivateKey = key
	return NewDocuSign(cfg)
}

// NewDocuSign builds the adapter from an explicit config.
func NewDocuSign(cfg DocuSignConfig) (*DocuSign, error) {
	if cfg.IntegrationKey == "" || cfg.UserID == "" || cfg.AccountID == "" || cfg.PrivateKey == nil {
		return nil, errors.New("docusign: integration key, user id, account id and private key are required")
	}
	if cfg.AuthHost == "" {
		cfg.AuthHost = "account-d.docusign.com"
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://demo.docusign.net/restapi"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 20 * time.Second}
	}
	if cfg.tokenURL == "" {
		cfg.tokenURL = "https://" + cfg.AuthHost + "/oauth/token"
	}
	return &DocuSign{cfg: cfg}, nil
}

// ParseRSAPrivateKey reads a PEM RSA key in PKCS#1 or PKCS#8 form.
func ParseRSAPrivateKey(pemData []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, errors.New("docusign: private key is not PEM")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("docusign: parse private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("docusign: private key is not RSA")
	}
	return rk, nil
}

// Name implements Adapter.
func (d *DocuSign) Name() string { return "DOCUSIGN" }

// Send implements Adapter: creates the envelope at DocuSign with status
// "sent" and returns DocuSign's envelopeId.
func (d *DocuSign) Send(ctx context.Context, req SendRequest) (SendResult, error) {
	if req.SignerEmail == "" || req.DocumentTitle == "" {
		return SendResult{}, errors.New("docusign: signer email and document title are required")
	}
	token, err := d.accessToken(ctx)
	if err != nil {
		return SendResult{}, err
	}
	name := req.SignerName
	if name == "" {
		name = req.SignerEmail
	}
	// The service holds no document bytes for an envelope (only a title and
	// optional vault reference/hash), so DocuSign gets a short text document
	// naming it; the signer signs it free-form.
	doc := fmt.Sprintf("%s\n\nZoiko Suite envelope %s\nPlease review and sign.\n", req.DocumentTitle, req.EnvelopeID)
	body := map[string]any{
		"emailSubject": truncate("Please sign: "+req.DocumentTitle, 100),
		"status":       "sent",
		"documents": []map[string]any{{
			"documentId":     "1",
			"name":           truncate(req.DocumentTitle, 100),
			"fileExtension":  "txt",
			"documentBase64": base64.StdEncoding.EncodeToString([]byte(doc)),
		}},
		"recipients": map[string]any{
			"signers": []map[string]any{{
				"email":        req.SignerEmail,
				"name":         name,
				"recipientId":  "1",
				"routingOrder": "1",
			}},
		},
		"customFields": map[string]any{
			"textCustomFields": []map[string]any{
				{"name": "zoiko_envelope_id", "value": req.EnvelopeID, "show": "false"},
				{"name": "zoiko_tenant_id", "value": req.TenantID, "show": "false"},
			},
		},
	}
	raw, _ := json.Marshal(body)
	endpoint := fmt.Sprintf("%s/v2.1/accounts/%s/envelopes", d.cfg.BaseURL, url.PathEscape(d.cfg.AccountID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return SendResult{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	resp, err := d.cfg.HTTPClient.Do(httpReq)
	if err != nil {
		return SendResult{}, fmt.Errorf("docusign: create envelope: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return SendResult{}, fmt.Errorf("docusign: create envelope: HTTP %d: %s", resp.StatusCode, docuSignError(respBody))
	}
	var out struct {
		EnvelopeID string `json:"envelopeId"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil || out.EnvelopeID == "" {
		return SendResult{}, fmt.Errorf("docusign: create envelope: no envelopeId in response")
	}
	return SendResult{ExternalRef: out.EnvelopeID}, nil
}

// accessToken returns a cached token or obtains one by JWT grant.
func (d *DocuSign) accessToken(ctx context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.token != "" && time.Now().Before(d.expires) {
		return d.token, nil
	}
	assertion, err := d.jwtAssertion(time.Now())
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := d.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("docusign: token: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("docusign: token: HTTP %d: %s", resp.StatusCode, docuSignError(body))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", errors.New("docusign: token: no access_token in response")
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 3600
	}
	d.token = tok.AccessToken
	// Refresh a minute early so a request never carries an expiring token.
	d.expires = time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second - time.Minute)
	return d.token, nil
}

// jwtAssertion builds the RS256 JWT DocuSign's JWT grant expects.
func (d *DocuSign) jwtAssertion(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss":   d.cfg.IntegrationKey,
		"sub":   d.cfg.UserID,
		"aud":   d.cfg.AuthHost,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
		"scope": "signature impersonation",
	})
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, d.cfg.PrivateKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("docusign: sign assertion: %w", err)
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// docuSignError extracts DocuSign's error code/message, or a trimmed body.
func docuSignError(body []byte) string {
	var e struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
		ErrorCode        string `json:"errorCode"`
		Message          string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil {
		switch {
		case e.ErrorCode != "":
			return e.ErrorCode + ": " + e.Message
		case e.Error != "":
			return strings.TrimSpace(e.Error + " " + e.ErrorDescription)
		}
	}
	return truncate(strings.TrimSpace(string(body)), 300)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// Status implements StatusChecker: GET the envelope at DocuSign and map its
// status (sent, delivered, completed, declined, voided) to ours.
func (d *DocuSign) Status(ctx context.Context, externalRef string) (string, error) {
	if externalRef == "" {
		return "", errors.New("docusign: envelope has no DocuSign reference")
	}
	token, err := d.accessToken(ctx)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/v2.1/accounts/%s/envelopes/%s", d.cfg.BaseURL, url.PathEscape(d.cfg.AccountID), url.PathEscape(externalRef))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := d.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("docusign: envelope status: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("docusign: envelope status: HTTP %d: %s", resp.StatusCode, docuSignError(body))
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Status == "" {
		return "", errors.New("docusign: envelope status: no status in response")
	}
	switch strings.ToLower(out.Status) {
	case "sent":
		return "SENT", nil
	case "delivered":
		return "DELIVERED", nil
	case "completed", "signed":
		return "SIGNED", nil
	case "declined":
		return "DECLINED", nil
	case "voided":
		return "VOIDED", nil
	default:
		return strings.ToUpper(out.Status), nil
	}
}
