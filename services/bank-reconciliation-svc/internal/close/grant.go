package close

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// GrantClient consumes financial-close-svc's period reperform grant (ACC-14, BR-17h, CTO directive D3; owner sign-off
// pending). It implements domain.PeriodAuthorizer and fails closed: only a 2xx answer that names a reference is an
// authorization. A refusal by the close service (expired, consumed, revoked, wrong scope, period changed, issuer not
// independent, no permission) is domain.ErrPeriodAuthorizationDenied; anything else (transport error, 5xx, an
// unreadable answer, the grant routes switched off) is domain.ErrPeriodAuthorizationUnavailable. Consuming is
// idempotent per supersession request on the close side, so a retry after a lost answer finds the same reference.
type GrantClient struct {
	baseURL     string
	principalID string
	http        *http.Client
	log         *zap.Logger
}

// NewGrantClient builds the client. principalID is the service identity financial-close-svc authorises for
// PERIOD_REPERFORM_GRANT_CONSUME.
func NewGrantClient(baseURL, principalID string, log *zap.Logger) *GrantClient {
	return &GrantClient{
		baseURL: baseURL, principalID: principalID, log: log,
		// A non-GET request is never retried by the transport, which is what we want: the caller retries the whole
		// execution, and the close side makes that safe.
		http: &http.Client{Timeout: 5 * time.Second, Transport: newRetryTransport()},
	}
}

type consumeBody struct {
	RequestID     string `json:"request_id"`
	LegalEntityID string `json:"legal_entity_id"`
	BankAccountID string `json:"bank_account_id"`
	RunID         string `json:"run_id"`
	Action        string `json:"action"`
	RequestedBy   string `json:"requested_by"`
	ApprovedBy    string `json:"approved_by"`
}

type consumeAnswer struct {
	Reference string `json:"reference"`
}

// ReperformAction is the one action a grant authorizes.
const ReperformAction = "BANKREC_RUN_REPERFORM"

// Consume spends scope.GrantID for the supersession request scope.RequestID.
func (c *GrantClient) Consume(ctx context.Context, scope domain.PeriodAuthorizationScope) (domain.PeriodAuthorization, error) {
	if scope.GrantID == "" || c.baseURL == "" {
		return domain.PeriodAuthorization{}, domain.ErrPeriodAuthorizationUnavailable
	}
	body, err := json.Marshal(consumeBody{
		RequestID: scope.RequestID, LegalEntityID: scope.LegalEntityID, BankAccountID: scope.BankAccountID,
		RunID: scope.RunID, Action: ReperformAction, RequestedBy: scope.RequestedBy, ApprovedBy: scope.ApprovedBy,
	})
	if err != nil {
		return domain.PeriodAuthorization{}, domain.ErrPeriodAuthorizationUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/v1/close/reperform-grants/"+scope.GrantID+"/consume", bytes.NewReader(body))
	if err != nil {
		return domain.PeriodAuthorization{}, domain.ErrPeriodAuthorizationUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", scope.TenantID)
	req.Header.Set("X-Principal-Id", c.principalID)

	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Error("financial-close-svc unreachable — failing closed on period authorization", zap.Error(err))
		return domain.PeriodAuthorization{}, domain.ErrPeriodAuthorizationUnavailable
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
		var ans consumeAnswer
		if err := json.NewDecoder(resp.Body).Decode(&ans); err != nil || ans.Reference == "" {
			c.log.Error("financial-close-svc answered a grant consume without a reference — failing closed")
			return domain.PeriodAuthorization{}, domain.ErrPeriodAuthorizationUnavailable
		}
		return domain.PeriodAuthorization{Reference: ans.Reference}, nil
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusNotFound && grantRouteExists(resp):
		var e struct {
			Code string `json:"error_code"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return domain.PeriodAuthorization{}, fmt.Errorf("%w: %s", domain.ErrPeriodAuthorizationDenied, e.Code)
	default:
		c.log.Error("unexpected status from financial-close-svc on a grant consume — failing closed", zap.Int("status", resp.StatusCode))
		return domain.PeriodAuthorization{}, domain.ErrPeriodAuthorizationUnavailable
	}
}

// grantRouteExists tells "the grant does not exist" (a refusal) from "the routes are not there / switched off" (an
// outage): the close service answers the latter with error_code reperform_grants_not_enabled.
func grantRouteExists(resp *http.Response) bool {
	var e struct {
		Code string `json:"error_code"`
	}
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	_ = json.Unmarshal(buf.Bytes(), &e)
	resp.Body = readCloser{bytes.NewReader(buf.Bytes())}
	return e.Code == "grant_not_found"
}

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }
