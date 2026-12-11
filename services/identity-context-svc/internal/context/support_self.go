package context

// Self-service support (11 Dec 2026). A person asks for help for themselves:
// they are the requester and the subject, they pick a support agent as the
// helper, and the request names no approver — any principal holding
// IDENTITY_SUPPORT_CONTEXT_APPROVE approves it, except the requester and the
// helper (Approve). The person, or the helper, can end it at any time (End).
//
// What an approved grant lets the helper do is decided in authorization-svc:
// it projects identity.support_context.attached into a read-only support
// session scoped to the subject, and /v1/authorize grants reads on that
// subject's records under it, nothing else.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/outbox"
	"zoiko.io/identity-context-svc/internal/siem"
)

// ActionSupportSessionWork is what makes a principal a support agent: only a
// holder can be chosen as a helper (IDENTITY_SUPPORT_SESSION_WORK,
// access-control 000072, role SUPPORT_AGENT).
const ActionSupportSessionWork = "IDENTITY_SUPPORT_SESSION_WORK"

// The reasons End records, so a reviewer can tell who stopped the access.
const (
	SupportEndedBySubject = "ENDED_BY_SUBJECT"
	SupportEndedByHelper  = "ENDED_BY_HELPER"
)

// SelfSupportRequest is a person's own request for help.
type SelfSupportRequest struct {
	SupportPrincipalID string `json:"support_principal_id"`
	ReasonCode         string `json:"reason_code"`
	Justification      string `json:"justification"`
	// TicketRef is optional: a person asking for help rarely has a ticket
	// number, so one is issued (SR-<ULID>).
	TicketRef     string `json:"ticket_ref,omitempty"`
	TTLSeconds    int    `json:"ttl_seconds"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

// RequestForSelf records a PENDING request in which callerID is both the
// requester and the subject. helperEligible answers whether the chosen helper
// is a support agent; an error from it refuses the request (fail closed).
// Nothing is granted, and nothing announced as attached, until Approve.
func (s *SupportService) RequestForSelf(
	ctx context.Context,
	tenantID, callerID string,
	req SelfSupportRequest,
	helperEligible func(helperID string) (bool, error),
) (*domain.SupportContext, error) {
	helper := strings.TrimSpace(req.SupportPrincipalID)
	switch {
	case tenantID == "" || callerID == "":
		return nil, fmt.Errorf("%w: tenant and caller are required", ErrRequestInvalid)
	case helper == "":
		return nil, fmt.Errorf("%w: support_principal_id (the helper) is required", ErrRequestInvalid)
	case helper == callerID:
		return nil, domain.ErrSupportHelperIsSelf
	case !domain.ValidSupportReason(req.ReasonCode):
		return nil, fmt.Errorf("%w: reason_code %q is not one of the recognised reasons", ErrRequestInvalid, req.ReasonCode)
	case len(strings.TrimSpace(req.Justification)) < s.policy.MinJustificationLength:
		return nil, fmt.Errorf("%w: describe the problem in at least %d characters", ErrRequestInvalid, s.policy.MinJustificationLength)
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if req.TTLSeconds <= 0 {
		ttl = s.policy.DefaultTTL
	}
	if ttl > s.policy.MaxTTL {
		return nil, fmt.Errorf("%w: requested %s, maximum is %s", domain.ErrSupportTTLExceeded, ttl, s.policy.MaxTTL)
	}
	if helperEligible == nil {
		return nil, fmt.Errorf("%w: no eligibility check", ErrRequestInvalid)
	}
	ok, err := helperEligible(helper)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, domain.ErrSupportHelperNotEligible
	}

	ticket := strings.TrimSpace(req.TicketRef)
	if ticket == "" {
		ticket = "SR-" + ulid.Make().String()
	}
	subject := callerID
	now := time.Now().UTC()
	sc := domain.SupportContext{
		SupportContextID:       "sup-" + ulid.Make().String(),
		TenantID:               tenantID,
		SupportPrincipalID:     helper,
		SubjectPrincipalID:     &subject,
		ReasonCode:             req.ReasonCode,
		Justification:          strings.TrimSpace(req.Justification),
		TicketRef:              ticket,
		RequestedByPrincipalID: callerID,
		ApprovalStatus:         domain.SupportPendingApproval,
		RequestedTTLSeconds:    int(ttl / time.Second),
		GrantedAt:              now,
		ExpiresAt:              now.Add(ttl),
		EvidenceID:             "ev-" + ulid.Make().String(),
		CorrelationID:          req.CorrelationID,
	}
	// No event: nothing is granted, or announced, until someone approves.
	if err := s.store.InsertSupportContextWithEvent(ctx, sc, outbox.Record{}); err != nil {
		return nil, fmt.Errorf("persist support request: %w", err)
	}
	s.siem.Stream(ctx, tenantID, "identity.support_context.requested", siem.SeverityHigh,
		fmt.Sprintf("Support requested by %s for themselves, helper %s, awaiting any eligible approver (ticket %s): %s",
			callerID, helper, ticket, sc.Justification))
	s.log.Info("support requested for self", zap.String("support_context_id", sc.SupportContextID),
		zap.String("subject", callerID), zap.String("helper", helper))
	return &sc, nil
}

// End stops a request or grant on behalf of its subject or its helper, for
// whom ending their own access needs no other permission. Anyone else gets
// ErrSupportContextNotFound, the same answer as a request that does not exist.
// Idempotent: ending an ended request reports success.
func (s *SupportService) End(ctx context.Context, tenantID, supportContextID, callerID, correlationID string) error {
	sc, err := s.store.FindSupportContext(ctx, supportContextID, tenantID)
	if err != nil {
		return fmt.Errorf("read support context: %w", err)
	}
	if sc == nil {
		return domain.ErrSupportContextNotFound
	}
	reason := ""
	switch {
	case sc.SubjectPrincipalID != nil && *sc.SubjectPrincipalID == callerID:
		reason = SupportEndedBySubject
	case sc.SupportPrincipalID == callerID:
		reason = SupportEndedByHelper
	default:
		return domain.ErrSupportContextNotFound
	}
	if sc.RevokedAt != nil {
		return nil
	}
	return s.Revoke(ctx, supportContextID, tenantID, reason, callerID, correlationID)
}

// ListMine returns the requests and grants callerID is part of, as subject or
// helper, newest first.
func (s *SupportService) ListMine(ctx context.Context, tenantID, callerID string) ([]domain.SupportContext, error) {
	return s.store.ListMySupportContexts(ctx, tenantID, callerID, 100)
}
