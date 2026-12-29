package events_test

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/authorization-svc/internal/cache"
	"zoiko.io/authorization-svc/internal/domain"
	"zoiko.io/authorization-svc/internal/events"
)

// identity-context-svc's identity.support_context.attached / .revoked
// (11 Dec 2026): an approved support grant becomes a read-only support
// session limited to the grant's subject; a revoked grant revokes it.

type grantStub struct {
	lifecycleStub
	created []domain.GrantSupportSessionParams
	revoked []string
	seen    map[string]bool
}

func (s *grantStub) CreateSupportSessionFromGrant(_ context.Context, p domain.GrantSupportSessionParams) (*domain.SupportSession, bool, error) {
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	if s.seen[p.SupportContextID] {
		return &domain.SupportSession{SupportContextID: p.SupportContextID}, false, nil
	}
	s.seen[p.SupportContextID] = true
	s.created = append(s.created, p)
	return &domain.SupportSession{SupportContextID: p.SupportContextID}, true, nil
}

func (s *grantStub) RevokeSupportSessionByContext(_ context.Context, tenantID, supportContextID, revokedBy string) (bool, error) {
	s.revoked = append(s.revoked, tenantID+"|"+supportContextID+"|"+revokedBy)
	return true, nil
}

func attachedPayload(expires time.Time) map[string]any {
	return map[string]any{
		"support_context_id": "sup-1", "tenant_id": "t-1", "support_principal_id": "P-ARJUN",
		"subject_principal_id": "P-PRIYA", "requested_by_principal_id": "P-PRIYA", "approver_principal_id": "P-ADMIN",
		"reason_code": "CUSTOMER_TICKET", "ticket_ref": "SR-1", "justification": "my profile is wrong",
		"granted_at": time.Now().UTC(), "expires_at": expires,
	}
}

func TestLifecycle_SupportAttached_CreatesScopedSession(t *testing.T) {
	stub := &grantStub{}
	c := events.NewLifecycleConsumer(zap.NewNop(), stub)
	for _, et := range []string{"identity.support_context.attached", "identity.support_context.revoked"} {
		if !events.LifecycleConsumedEventTypes()[et] {
			t.Fatalf("%s is not subscribed", et)
		}
	}
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	if err := c.Handle(context.Background(), lifecycleEnvelope(t, "evt-a1", "identity.support_context.attached", "t-1", attachedPayload(expires))); err != nil {
		t.Fatal(err)
	}
	if len(stub.created) != 1 {
		t.Fatalf("created: %+v", stub.created)
	}
	p := stub.created[0]
	if p.TenantID != "t-1" || p.SupportContextID != "sup-1" || p.SupportOperatorID != "P-ARJUN" || p.SubjectPrincipalID != "P-PRIYA" ||
		p.TicketRef != "SR-1" || p.RequestedBy != "P-PRIYA" || !p.ExpiresAt.Equal(expires) {
		t.Fatalf("session params: %+v", p)
	}
	if len(p.AllowedActions) != 1 || p.AllowedActions[0] != "IDENTITY_CONTEXT_CACHE_REFRESH" {
		t.Fatalf("the only write a grant allows is the cache refresh: %v", p.AllowedActions)
	}
}

func TestLifecycle_SupportAttachedTwice_OneSession(t *testing.T) {
	stub := &grantStub{}
	expires := time.Now().UTC().Add(time.Hour)
	// Two consumers, as after a restart: the in-process dedupe does not help,
	// the store's idempotence must.
	for _, id := range []string{"evt-a1", "evt-a2"} {
		c := events.NewLifecycleConsumer(zap.NewNop(), stub)
		if err := c.Handle(context.Background(), lifecycleEnvelope(t, id, "identity.support_context.attached", "t-1", attachedPayload(expires))); err != nil {
			t.Fatal(err)
		}
	}
	if len(stub.created) != 1 {
		t.Fatalf("a redelivered grant made %d sessions", len(stub.created))
	}
}

func TestLifecycle_SupportRevoked_RevokesSession(t *testing.T) {
	stub := &grantStub{}
	c := events.NewLifecycleConsumer(zap.NewNop(), stub)
	err := c.Handle(context.Background(), lifecycleEnvelope(t, "evt-r1", "identity.support_context.revoked", "t-1", map[string]any{
		"support_context_id": "sup-1", "tenant_id": "t-1", "support_principal_id": "P-ARJUN", "reason": "ENDED_BY_SUBJECT", "actor": "P-PRIYA",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.revoked) != 1 || stub.revoked[0] != "t-1|sup-1|P-PRIYA" {
		t.Fatalf("revoked: %v", stub.revoked)
	}
}

func TestLifecycle_SupportAttachedExpired_Skipped(t *testing.T) {
	stub := &grantStub{}
	c := events.NewLifecycleConsumer(zap.NewNop(), stub)
	for name, p := range map[string]map[string]any{
		"expired": attachedPayload(time.Now().UTC().Add(-time.Minute)),
		"no grant id": func() map[string]any {
			m := attachedPayload(time.Now().Add(time.Hour))
			delete(m, "support_context_id")
			return m
		}(),
		"no operator": func() map[string]any {
			m := attachedPayload(time.Now().Add(time.Hour))
			delete(m, "support_principal_id")
			return m
		}(),
	} {
		if err := c.Handle(context.Background(), lifecycleEnvelope(t, "evt-"+name, "identity.support_context.attached", "t-1", p)); err != nil {
			t.Fatalf("%s: a malformed or stale grant is committed, not retried: %v", name, err)
		}
	}
	if len(stub.created) != 0 {
		t.Fatalf("made a session from a bad grant: %+v", stub.created)
	}
}

// The store main wires into the lifecycle consumer is the cache wrapper; it
// must pass the grant writes through, or every grant event is skipped.
var _ events.SupportGrantProjector = (*cache.Store)(nil)
