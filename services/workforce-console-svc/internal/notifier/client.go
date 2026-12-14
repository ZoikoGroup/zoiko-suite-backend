// Package notifier delivers the register's notices to notification-svc as IN_APP
// notifications. IN_APP is the one channel where "sent" honestly means delivered:
// the notification row is the delivery, and the recipient reads it from the same
// register. Email is deliberately not used here.
package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/store"
)

type Client struct {
	base      string
	principal string
	http      *http.Client
}

// New builds a client that sends as the service identity principal.
func New(baseURL, principal string, c *http.Client) *Client {
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), principal: principal, http: c}
}

type sendBody struct {
	RecipientPrincipalID string `json:"recipient_principal_id"`
	LegalEntityID        string `json:"legal_entity_id"`
	Channel              string `json:"channel"`
	Subject              string `json:"subject"`
	Body                 string `json:"body"`
	SourceEventType      string `json:"source_event_type"`
	SourceReference      string `json:"source_reference"`
	CorrelationID        string `json:"correlation_id"`
	PurposeContext       string `json:"purpose_context"`
	IdempotencyKey       string `json:"idempotency_key"`
}

// Send delivers one notice. The idempotency key is the notice's own key, so a
// retry after a lost answer is collapsed by notification-svc instead of sending
// twice. The returned code is fixed vocabulary, never the service's own text.
func (c *Client) Send(ctx context.Context, n domain.Notification) (store.DeliveryOutcome, string) {
	if c.base == "" {
		return store.RetryLater, "NOT_CONFIGURED"
	}
	body, _ := json.Marshal(sendBody{
		RecipientPrincipalID: n.RecipientPrincipalID, LegalEntityID: n.LegalEntityID, Channel: "IN_APP",
		Subject: n.Subject, Body: n.Body, SourceEventType: "workforce." + strings.ToLower(string(n.Kind)),
		SourceReference: n.SourceRef, CorrelationID: n.CorrelationID,
		PurposeContext: "workforce.notification", IdempotencyKey: n.Key,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/notifications", bytes.NewReader(body))
	if err != nil {
		return store.GiveUp, "BAD_REQUEST"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", n.TenantID)
	req.Header.Set("X-Principal-Id", c.principal)
	req.Header.Set("X-Legal-Entity-Id", n.LegalEntityID)
	req.Header.Set("X-Correlation-ID", n.CorrelationID)
	req.Header.Set("X-Request-Id", uuid.NewString())
	req.Header.Set("X-Source-Channel", "system")
	req.Header.Set("X-Purpose-Context", "workforce.notification")
	req.Header.Set("Idempotency-Key", n.Key)
	resp, err := c.http.Do(req)
	if err != nil {
		return store.RetryLater, "UNREACHABLE"
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return classify(resp.StatusCode, raw)
}

// classify turns an answer into an outcome. A grant that is missing (401, 403)
// is retried, because it clears once someone adds it; a request the service will
// never accept (other 4xx) is given up on.
func classify(status int, body []byte) (store.DeliveryOutcome, string) {
	switch {
	case status == http.StatusOK || status == http.StatusCreated:
		// notification-svc answers 201 even when delivery failed (a refused
		// recipient, an unresolvable address): read the status it recorded.
		var r struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(body, &r) == nil && strings.EqualFold(r.Status, "FAILED") {
			return store.GiveUp, "DELIVERY_FAILED"
		}
		return store.Delivered, ""
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return store.RetryLater, fmt.Sprintf("HTTP_%d", status)
	case status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500:
		return store.RetryLater, fmt.Sprintf("HTTP_%d", status)
	default:
		return store.GiveUp, fmt.Sprintf("HTTP_%d", status)
	}
}
