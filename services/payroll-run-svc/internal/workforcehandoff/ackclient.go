package workforcehandoff

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// AckClient sends Payroll's answer to workforce-console-svc as its own service
// identity. That identity holds WORKFORCE_HANDOFF_ACKNOWLEDGE and nothing the HR
// staff who request a handoff hold.
type AckClient struct {
	baseURL   string
	principal string
	http      *http.Client
}

func NewAckClient(baseURL, principal string, c *http.Client) *AckClient {
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	return &AckClient{baseURL: strings.TrimRight(baseURL, "/"), principal: principal, http: c}
}

type ackBody struct {
	ExpectedVersion int    `json:"expected_version"`
	Outcome         string `json:"outcome"`
	AckRef          string `json:"ack_ref,omitempty"`
	ReasonCode      string `json:"reason_code,omitempty"`
}

func (c *AckClient) Acknowledge(ctx context.Context, a Answer) (Outcome, error) {
	b := ackBody{ExpectedVersion: a.ExpectedVersion, Outcome: "REJECTED", ReasonCode: a.ReasonCode}
	if a.Accepted {
		b = ackBody{ExpectedVersion: a.ExpectedVersion, Outcome: "ACCEPTED", AckRef: a.AckRef}
	}
	raw, _ := json.Marshal(b)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/v1/workforce/handoffs/"+url.PathEscape(a.HandoffID)+"/acknowledge", bytes.NewReader(raw))
	if err != nil {
		return Retry, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", a.TenantID)
	req.Header.Set("X-Principal-Id", c.principal)
	req.Header.Set("X-Legal-Entity-Id", a.LegalEntityID)
	req.Header.Set("X-Correlation-ID", a.CorrelationID)
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Source-Channel", "system")
	req.Header.Set("X-Purpose-Context", "payroll.handoff.acknowledge")
	req.Header.Set("Idempotency-Key", a.IdempotencyKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return Retry, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return classify(resp.StatusCode, body)
}

// classify turns the register's answer into what the consumer should do. Only
// the service's own error code is read; nothing else from the body is kept.
func classify(status int, body []byte) (Outcome, error) {
	var e struct {
		Code string `json:"error_code"`
	}
	_ = json.Unmarshal(body, &e)
	err := fmt.Errorf("workforce-console-svc answered %d %s", status, e.Code)
	switch {
	case status == http.StatusOK:
		return Recorded, nil
	case status == http.StatusNotFound:
		return Stale, err // gone, or another tenant's
	case status == http.StatusConflict:
		// version_conflict (the handoff was retried since) or invalid transition
		// (already answered): this message is obsolete.
		return Stale, err
	case status == http.StatusForbidden && e.Code == "separation_of_duties":
		return Refused, err
	case status == http.StatusForbidden:
		return Retry, err // the grant is missing: wait for the operator, do not drop
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return Refused, err
	default:
		return Retry, err
	}
}
