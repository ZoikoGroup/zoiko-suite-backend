package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
)

// The Global Accounting Kernel lives in general-ledger-svc. Two things the period close needs from it: what the kernel knows about
// whether a period is ready (open reconciliation cases, failed postings, foreign items awaiting revaluation, journals in the review
// queue), and the period seal — the close watermark that no later posting can slip under.

// GetKernelCloseEvidence asks the kernel whether a period of an entity is ready to close. A failure to ask is an error, never an
// empty answer: "could not check" must not read as "nothing to report".
func (c *Clients) GetKernelCloseEvidence(ctx context.Context, tenantID, principalID, legalEntityID, fiscalPeriod string, require []string) (*domain.KernelCloseEvidence, error) {
	u, err := url.Parse(c.ledgerURL + "/v1/close-evidence")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("legal_entity_id", legalEntityID)
	q.Set("fiscal_period", fiscalPeriod)
	if len(require) > 0 {
		q.Set("require", strings.Join(require, ","))
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	c.kernelHeaders(req, tenantID, principalID, legalEntityID)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body) //nolint:errcheck
		return nil, fmt.Errorf("%w: kernel close evidence answered %d", domain.ErrGLServiceUnavailable, resp.StatusCode)
	}
	var ev domain.KernelCloseEvidence
	if err := json.NewDecoder(resp.Body).Decode(&ev); err != nil {
		return nil, fmt.Errorf("decode kernel close evidence: %w", err)
	}
	return &ev, nil
}

// ApplyKernelPeriodSeal seals a period in the kernel (hard close), reopens its seal under named authority, or seals it again after a
// reopen. changed is false when the kernel had nothing to do: a period sealed already, or a REOPEN of a period that is not sealed
// (never sealed, closed before the kernel kept seals, or reopened already). Anything else that is not a success is an error.
//
// idempotencyKey names this one command (tracker ID-14): the kernel binds a REOPEN or RESEAL to it, so a resend with the same key
// changes nothing and is answered with the seal as it now stands. That answer is checked: a success whose seal is not in the state
// the action leads to (a REOPEN answered SEALED, because the period was sealed again since) is not reported as done.
//
// A 409 is read by its code (tracker XC-15), never as a success on its own. state_conflict says the seal is not in a state the
// action applies to, and each action knows what that state is:
//   - SEAL: the period has a seal that is not SEALED, so it was reopened (an aborted close lifts the seal it took): seal it again
//     with RESEAL. Reading this as "already sealed" let a retried close complete with GL open to postings.
//   - RESEAL: the period has no reopened seal (it was closed before the kernel kept seals): SEAL it.
//   - REOPEN: the period is not sealed: nothing to reopen.
//
// Any other 409 (idempotency_key_conflict: this key was used for another request; or an older kernel that does not say) is an
// error, and the close stops.
func (c *Clients) ApplyKernelPeriodSeal(ctx context.Context, tenantID, principalID, legalEntityID, fiscalPeriod, action, authorityRef, reason, idempotencyKey string) (changed bool, err error) {
	changed, status, state, code, err := c.sealOnce(ctx, tenantID, principalID, legalEntityID, fiscalPeriod, action, authorityRef, reason, idempotencyKey)
	if err != nil {
		return false, err
	}
	if status == http.StatusConflict && code == "state_conflict" {
		switch action {
		case "REOPEN":
			return false, nil
		case "SEAL":
			action = "RESEAL"
		case "RESEAL":
			action = "SEAL"
		}
		// one switch only: if the other action is refused too, the seal moved under this request, and the close stops
		changed, status, state, code, err = c.sealOnce(ctx, tenantID, principalID, legalEntityID, fiscalPeriod, action, "", "", idempotencyKey)
		if err != nil {
			return false, err
		}
	}
	switch status {
	case http.StatusOK, http.StatusCreated:
		want := "SEALED"
		if action == "REOPEN" {
			want = "REOPENED"
		}
		if state != want {
			return false, fmt.Errorf("%w: the kernel answered %s with a seal that is %q, not %s", domain.ErrGLServiceUnavailable, action, state, want)
		}
		return changed, nil
	default:
		if code != "" {
			return false, fmt.Errorf("%w: the kernel answered %d %s to %s", domain.ErrGLServiceUnavailable, status, code, action)
		}
		return false, fmt.Errorf("%w: the kernel answered %d to %s", domain.ErrGLServiceUnavailable, status, action)
	}
}

// sealOnce sends one seal action. code is the error code of a refusal ("" on a success, or when the body does not say).
func (c *Clients) sealOnce(ctx context.Context, tenantID, principalID, legalEntityID, fiscalPeriod, action, authorityRef, reason, idempotencyKey string) (changed bool, status int, state, code string, err error) {
	body, _ := json.Marshal(map[string]string{"legal_entity_id": legalEntityID, "fiscal_period": fiscalPeriod, "action": action, "authority_ref": authorityRef, "reason": reason})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ledgerURL+"/v1/period-seals", bytes.NewReader(body))
	if err != nil {
		return false, 0, "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	c.kernelHeaders(req, tenantID, principalID, legalEntityID)
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey) // the caller's, so a resend of this command is recognised as one
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, 0, "", "", domain.ErrGLServiceUnavailable
	}
	defer resp.Body.Close()
	var out struct {
		Existing bool   `json:"existing"`
		Status   string `json:"status"`
		Error    string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return !out.Existing, resp.StatusCode, out.Status, out.Error, nil
}

func (c *Clients) kernelHeaders(req *http.Request, tenantID, principalID, legalEntityID string) {
	req.Header.Set("X-Tenant-Id", tenantID)
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Legal-Entity-Id", legalEntityID)
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Source-Channel", "service")
	if req.Method != http.MethodGet {
		req.Header.Set("Idempotency-Key", uuid.NewString())
	}
	if corr := req.Header.Get("X-Correlation-ID"); corr == "" {
		req.Header.Set("X-Correlation-ID", uuid.NewString())
	}
}
