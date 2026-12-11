package store_test

import (
	"errors"
	"testing"
	"time"

	"zoiko.io/authorization-svc/internal/domain"
)

// 000049 on a real database (AUTHZ_IT_DSN, NOBYPASSRLS): a support session
// made from an approved identity-context-svc support grant (11 Dec 2026). The
// grant's id links them, so a redelivered event makes no second session and a
// revocation finds the session by the grant.

func grantParams(f *fixture) domain.GrantSupportSessionParams {
	return domain.GrantSupportSessionParams{
		TenantID: f.tenant, SupportContextID: "sup-it-" + f.tenant[:8], SupportOperatorID: "arjun",
		SubjectPrincipalID: "priya", TicketRef: "SR-IT-1", Purpose: "CUSTOMER_TICKET",
		AllowedActions: []string{"IDENTITY_CONTEXT_CACHE_REFRESH"}, RequestedBy: "priya",
		ExpiresAt: time.Now().UTC().Add(time.Hour).Truncate(time.Second),
	}
}

func TestPgStore_SupportSessionFromGrant_Idempotent(t *testing.T) {
	f := newFixture(t)
	p := grantParams(f)

	ss, created, err := f.s.CreateSupportSessionFromGrant(f.ctx, p)
	if err != nil || !created {
		t.Fatalf("first create: created=%v err=%v", created, err)
	}
	if ss.SupportContextID != p.SupportContextID || ss.SubjectPrincipalID != "priya" || ss.SupportOperatorID != "arjun" {
		t.Errorf("link and subject not recorded: %+v", ss)
	}
	if ss.ReadOnly || !ss.TenantConsentObtained || ss.AllowBulkExport || ss.Status != domain.SupportSessionStatusActive ||
		len(ss.AllowedActions) != 1 || ss.AllowedActions[0] != "IDENTITY_CONTEXT_CACHE_REFRESH" {
		t.Errorf("a grant's session reads, writes only its named action, is consented, export off and ACTIVE: %+v", ss)
	}
	if !ss.ExpiresAt.Equal(p.ExpiresAt) {
		t.Errorf("expires_at = %v, want the grant's %v", ss.ExpiresAt, p.ExpiresAt)
	}

	again, created, err := f.s.CreateSupportSessionFromGrant(f.ctx, p)
	if err != nil || created {
		t.Fatalf("redelivered create: created=%v err=%v", created, err)
	}
	if again.SessionID != ss.SessionID {
		t.Errorf("a redelivered grant made a second session: %s vs %s", again.SessionID, ss.SessionID)
	}
}

func TestPgStore_SupportSessionByContext_RevokeAndFind(t *testing.T) {
	f := newFixture(t)
	p := grantParams(f)
	ss, _, err := f.s.CreateSupportSessionFromGrant(f.ctx, p)
	if err != nil {
		t.Fatal(err)
	}

	found, err := f.s.FindSupportSessionByContextID(f.ctx, p.SupportContextID, f.tenant)
	if err != nil || found.SessionID != ss.SessionID {
		t.Fatalf("find by grant: %+v %v", found, err)
	}
	if _, err := f.s.FindSupportSessionByContextID(f.ctx, "sup-missing", f.tenant); !errors.Is(err, domain.ErrSupportSessionNotFound) {
		t.Errorf("unknown grant: %v, want ErrSupportSessionNotFound", err)
	}

	revoked, err := f.s.RevokeSupportSessionByContext(f.ctx, f.tenant, p.SupportContextID, "priya")
	if err != nil || !revoked {
		t.Fatalf("revoke by grant: %v %v", revoked, err)
	}
	revoked, err = f.s.RevokeSupportSessionByContext(f.ctx, f.tenant, p.SupportContextID, "priya")
	if err != nil || revoked {
		t.Errorf("a second revoke changes nothing: %v %v", revoked, err)
	}
	found, err = f.s.FindSupportSessionByContextID(f.ctx, p.SupportContextID, f.tenant)
	if err != nil || found.Status != domain.SupportSessionStatusRevoked || found.RevokedBy == nil || *found.RevokedBy != "priya" {
		t.Fatalf("after revoke: %+v %v", found, err)
	}
}
