package store_test

// Self-service support requests (11 Dec 2026): a person asks for help for
// themselves, so nobody names the approver up front; any eligible approver
// approves and is then recorded. Migration 000028.

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/outbox"
	"zoiko.io/identity-context-svc/internal/store"
)

func selfRequest(id, subject, helper string, now time.Time) domain.SupportContext {
	return domain.SupportContext{
		SupportContextID: id, TenantID: "t-1", SupportPrincipalID: helper, SubjectPrincipalID: &subject,
		ReasonCode: domain.SupportReasonCustomerTicket, Justification: "my profile details are wrong, please check",
		TicketRef: "SR-" + id, RequestedByPrincipalID: subject, ApprovalStatus: domain.SupportPendingApproval,
		RequestedTTLSeconds: 3600, GrantedAt: now, ExpiresAt: now.Add(time.Hour), EvidenceID: "ev-" + id, CorrelationID: "c-" + id,
	}
}

func TestPgStore_SupportRequestWithOpenApprover_RecordsWhoeverApproves(t *testing.T) {
	ctx := context.Background()
	s := store.New(openTestPool(t), zap.NewNop())
	now := time.Now().UTC()
	require.NoError(t, s.InsertSupportContextWithEvent(ctx, selfRequest("sup-1", "priya", "arjun", now), outbox.Record{}))

	got, err := s.FindSupportContext(ctx, "sup-1", "t-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, "", got.ApproverPrincipalID, "an open request names no approver")

	at := time.Now().UTC()
	changed, err := s.ApproveSupportContextWithEvent(ctx, "sup-1", "t-1", "admin-1", at, at.Add(time.Hour), outbox.Record{})
	require.NoError(t, err)
	require.True(t, changed)

	got, err = s.FindSupportContext(ctx, "sup-1", "t-1")
	require.NoError(t, err)
	require.Equal(t, "admin-1", got.ApproverPrincipalID, "the approver is recorded once someone approves")
	require.Equal(t, domain.SupportApproved, got.ApprovalStatus)

	changed, err = s.ApproveSupportContextWithEvent(ctx, "sup-1", "t-1", "admin-2", at, at.Add(time.Hour), outbox.Record{})
	require.NoError(t, err)
	require.False(t, changed, "a second approver changes nothing")
}

func TestPgStore_ListMySupportContexts_SubjectAndHelperOnly(t *testing.T) {
	ctx := context.Background()
	s := store.New(openTestPool(t), zap.NewNop())
	now := time.Now().UTC()
	require.NoError(t, s.InsertSupportContextWithEvent(ctx, selfRequest("sup-1", "priya", "arjun", now), outbox.Record{}))
	require.NoError(t, s.InsertSupportContextWithEvent(ctx, selfRequest("sup-2", "bob", "carol", now.Add(time.Second)), outbox.Record{}))

	for who, want := range map[string][]string{"priya": {"sup-1"}, "arjun": {"sup-1"}, "carol": {"sup-2"}, "nobody": nil} {
		rows, err := s.ListMySupportContexts(ctx, "t-1", who, 50)
		require.NoError(t, err)
		var ids []string
		for _, r := range rows {
			ids = append(ids, r.SupportContextID)
		}
		require.Equal(t, want, ids, who)
	}
}

func TestPgStore_Migration000028DownIsRefusedWhileAnApproverIsOpen(t *testing.T) {
	ctx := context.Background()
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop())
	_, thisFile, _, _ := runtime.Caller(0)
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(filepath.Dir(thisFile), "../../deployments/migrations", name))
		require.NoError(t, err)
		return string(b)
	}
	now := time.Now().UTC()
	require.NoError(t, s.InsertSupportContextWithEvent(ctx, selfRequest("sup-1", "priya", "arjun", now), outbox.Record{}))

	_, err := pool.Exec(ctx, read("000028_support_open_approver.down.sql"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "000028 down refused")

	at := time.Now().UTC()
	changed, err := s.ApproveSupportContextWithEvent(ctx, "sup-1", "t-1", "admin-1", at, at.Add(time.Hour), outbox.Record{})
	require.NoError(t, err)
	require.True(t, changed)
	_, err = pool.Exec(ctx, read("000028_support_open_approver.down.sql"))
	require.NoError(t, err, "with every approver named the down migration applies")
	_, err = pool.Exec(ctx, read("000028_support_open_approver.up.sql"))
	require.NoError(t, err, "and the up migration applies again")
}
