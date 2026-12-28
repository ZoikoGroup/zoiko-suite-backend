package clients

// Tracker TR-05d4c (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B48): a return's correction reaches
// general-ledger-svc and intercompany-accounting-svc as treasury's own workload. Each call goes over mutual TLS to the
// receiving service's workload port (TR-05d4b) with an identity envelope identity-context issued to treasury for that
// tenant and audience (TR-05d4a); the person who ran the correction is named as its accountable actor, and their
// principal is not sent.
//
// A tenant listed in TREASURY_WORKLOAD_FORWARD_TENANTS, or every tenant while TREASURY_WORKLOAD_IDENTITY is off, is
// still reached the interim way (the person's principal forwarded to the plaintext ports). Otherwise there is no
// fallback: when the envelope cannot be had the call fails (ErrWorkloadIdentityRefused / ErrWorkloadIdentityUnavailable)
// and the return stays CORRECTION_PENDING.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/workloadid"
)

// The audiences treasury's envelopes are issued for: each receiving service accepts only its own.
const (
	AudienceLedger       = "general-ledger-svc"
	AudienceIntercompany = "intercompany-accounting-svc"
)

// WorkloadTokens issues treasury's envelopes (internal/workloadid.Source).
type WorkloadTokens interface {
	Token(ctx context.Context, tenantID, audience string) (string, error)
	Invalidate(tenantID, audience, token string)
}

// WorkloadIdentity configures the workload path of a return's correction.
type WorkloadIdentity struct {
	Tokens WorkloadTokens
	// HTTP presents treasury's certificate; the envelopes are bound to it.
	HTTP *http.Client
	// LedgerURL and IntercompanyURL are the receiving services' workload ports (https://...:8449).
	LedgerURL       string
	IntercompanyURL string
	// ForwardTenants are the tenants still reached the interim way (transitional; each use is logged).
	ForwardTenants []string
}

type workloadRoute struct {
	tokens  WorkloadTokens
	http    *http.Client
	urls    map[string]string
	forward map[string]bool
}

// WithWorkloadIdentity sends return corrections as treasury's workload, except for w.ForwardTenants.
func (c *TransferClients) WithWorkloadIdentity(w WorkloadIdentity) *TransferClients {
	r := &workloadRoute{tokens: w.Tokens, http: w.HTTP, forward: map[string]bool{},
		urls: map[string]string{AudienceLedger: strings.TrimRight(w.LedgerURL, "/"), AudienceIntercompany: strings.TrimRight(w.IntercompanyURL, "/")}}
	for _, t := range w.ForwardTenants {
		if t = strings.TrimSpace(t); t != "" {
			r.forward[t] = true
		}
	}
	c.workload = r
	return c
}

// ReturnCorrectionIdentity is how a return's correction in tenantID reaches general-ledger-svc and
// intercompany-accounting-svc: domain.CorrectionIdentityWorkload or domain.CorrectionIdentityForwarded.
func (c *TransferClients) ReturnCorrectionIdentity(tenantID string) string {
	if c.workload == nil || c.workload.forward[tenantID] {
		return domain.CorrectionIdentityForwarded
	}
	return domain.CorrectionIdentityWorkload
}

// TransferPostingIdentity is how a settled transfer's journal and intercompany pair in tenantID reach
// general-ledger-svc and intercompany-accounting-svc (tracker TR-05b2, B50): the same per-tenant switch as a return's
// correction, so a tenant moves to the workload once, for both.
func (c *TransferClients) TransferPostingIdentity(tenantID string) string {
	return c.ReturnCorrectionIdentity(tenantID)
}

// accountableActor is the accountable_actor_id a correction request names: the person who ran it, when the workload
// sends it. A forwarded request names nobody, so it is the same request it was before TR-05d4c.
func (c *TransferClients) accountableActor(tenantID, principalID string) string {
	if c.ReturnCorrectionIdentity(tenantID) == domain.CorrectionIdentityWorkload {
		return principalID
	}
	return ""
}

// returnCall makes one call of a return's correction to audience's service at path. Forwarded: the interim request
// (doJSON, the plaintext URL). Workload: the envelope for the tenant and audience over mutual TLS, without the
// person's principal; a 401 (the envelope refused: it expired early, or the certificate was renewed since it was
// issued) drops that envelope and the pooled connections and is tried once more with a new one. Every call of a
// correction is idempotent downstream, so sending it again is safe.
func (c *TransferClients) returnCall(ctx context.Context, audience, method, path, tenantID, principalID, correlationID string, body []byte, out interface{}) error {
	return c.serviceCall(ctx, "return correction", audience, method, path, tenantID, principalID, correlationID, body, out)
}

// serviceCall is returnCall for any of treasury's calls under the per-tenant switch (a return's correction, and since
// TR-05b2 a settled transfer's journal and pair); what names it in the forwarding log.
func (c *TransferClients) serviceCall(ctx context.Context, what, audience, method, path, tenantID, principalID, correlationID string, body []byte, out interface{}) error {
	if c.ReturnCorrectionIdentity(tenantID) == domain.CorrectionIdentityForwarded {
		if c.workload != nil {
			c.log.Warn(what+" forwards the person's principal (TREASURY_WORKLOAD_FORWARD_TENANTS)",
				zap.String("tenant_id", tenantID), zap.String("audience", audience), zap.String("correlation_id", correlationID))
		}
		base := c.ledgerURL
		if audience == AudienceIntercompany {
			base = c.intercompanyURL
		}
		return c.doJSON(ctx, method, base+path, tenantID, principalID, correlationID, body, out)
	}
	w := c.workload
	for attempt := 1; ; attempt++ {
		token, err := w.tokens.Token(ctx, tenantID, audience)
		if err != nil {
			c.log.Error("treasury's workload envelope could not be obtained", zap.String("tenant_id", tenantID),
				zap.String("audience", audience), zap.String("correlation_id", correlationID), zap.Error(err))
			if errors.Is(err, workloadid.ErrRefused) {
				return fmt.Errorf("%w: %v", domain.ErrWorkloadIdentityRefused, err)
			}
			return fmt.Errorf("%w: %v", domain.ErrWorkloadIdentityUnavailable, err)
		}
		err = c.doAsWorkload(ctx, w.http, method, w.urls[audience]+path, token, tenantID, correlationID, body, out)
		var se *statusError
		if attempt == 1 && errors.As(err, &se) && se.status == http.StatusUnauthorized {
			c.log.Warn("workload envelope refused; retrying once with a new one", zap.String("tenant_id", tenantID),
				zap.String("audience", audience), zap.String("code", se.code), zap.String("correlation_id", correlationID))
			w.tokens.Invalidate(tenantID, audience, token)
			w.http.CloseIdleConnections()
			continue
		}
		return err
	}
}

// doAsWorkload sends the request with treasury's envelope. X-Tenant-Id repeats the envelope's tenant (the receiving
// identity gate refuses a contradicting one); X-Principal-Id is never sent: the principal is the envelope's.
func (c *TransferClients) doAsWorkload(ctx context.Context, client *http.Client, method, url, token, tenantID, correlationID string, body []byte, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Correlation-ID", correlationID)
	return readAnswer(client, req, out)
}

// readAnswer sends req and decodes a 2xx answer into out; any other status is a *statusError with the service's error
// code and message. An RFC 9457 problem document (TR-18b) carries them as "code" and "detail"; older bodies as "error"
// and "message" (or "detail"). The stable code wins over the legacy "error", which some services used for the sentence.
func readAnswer(client *http.Client, req *http.Request, out interface{}) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Members are read one by one, so a member of another type (a numeric "code") loses only itself.
		var e map[string]any
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&e)
		return &statusError{status: resp.StatusCode, code: firstOf(e, "code", "error"), message: firstOf(e, "detail", "message")}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// firstOf returns the first of the named members that is a non-empty string.
func firstOf(body map[string]any, names ...string) string {
	for _, n := range names {
		if v, ok := body[n].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

// identityErr reports whether err is the workload identity's own failure, which is passed on as it is (it is neither
// the receiving service's refusal nor its outage).
func identityErr(err error) bool {
	return errors.Is(err, domain.ErrWorkloadIdentityRefused) || errors.Is(err, domain.ErrWorkloadIdentityUnavailable)
}

// FindReturnCorrectionJournal returns the journal general-ledger-svc committed under a return's correction ref
// (treasury-return:<return_id>), as the correction itself reaches it (FindTreasuryTransferJournal is the transfer's).
func (c *TransferClients) FindReturnCorrectionJournal(ctx context.Context, tenantID, principalID, correlationID, ref string) (string, bool, error) {
	var out postingBySource
	err := c.returnCall(ctx, AudienceLedger, http.MethodGet, "/v1/postings/by-source?source_event_id="+url.QueryEscape(ref),
		tenantID, principalID, correlationID, nil, &out)
	var se *statusError
	switch {
	case errors.As(err, &se) && se.status == http.StatusNotFound:
		return "", false, nil
	case identityErr(err):
		return "", false, err
	case err != nil:
		if refused, ok := refusedByAdapter(err); ok {
			return "", false, fmt.Errorf("%w: reading the correction under %s: %d %s %s", domain.ErrLedgerRefused, ref, refused.status, refused.code, refused.message)
		}
		c.log.Error("general-ledger-svc GetPostingBySource failed", zap.Error(err))
		return "", false, domain.ErrGLServiceUnavailable
	}
	if out.Status != "COMMITTED" || out.JournalID == nil || *out.JournalID == "" {
		return "", false, nil
	}
	return *out.JournalID, true, nil
}
