//go:build integration

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/store"
)

type noticeRow struct {
	Kind, Key, Recipient, Status, LastError string
	Attempts                                int
	Future                                  bool
}

// notices reads the tenant's notices through row level security, as the app does.
func notices(t *testing.T, pool *pgxpool.Pool, tenant string) []noticeRow {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `SELECT kind, notification_key, recipient_principal_id, status, COALESCE(last_error,''),
		attempts, next_attempt_at > now() FROM workforce_notifications ORDER BY created_at, notification_key`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []noticeRow
	for rows.Next() {
		var r noticeRow
		if err := rows.Scan(&r.Kind, &r.Key, &r.Recipient, &r.Status, &r.LastError, &r.Attempts, &r.Future); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestRejectingAHandoffTellsWhoRequestedItOncePerAttempt(t *testing.T) {
	s, pool := setup(t)
	ctx := tctx("T1")
	a := completedAction(t, s, "T1", "ONBOARDING", "onb-1")
	created, err := s.CreateHandoff(ctx, handoffReq(a), meta("hr-ann"))
	if err != nil {
		t.Fatal(err)
	}
	id := created.Handoff.HandoffID
	if n := notices(t, pool, "T1"); len(n) != 0 {
		t.Fatalf("a request alone owes no notice: %v", n)
	}
	m := meta("svc-payroll")
	req := domain.AcknowledgeRequest{ExpectedVersion: 1, Outcome: domain.OutcomeRejected, ReasonCode: "WORKER_NOT_FOUND"}
	if _, err := s.Acknowledge(ctx, id, req, m); err != nil {
		t.Fatal(err)
	}
	// Replaying the same answer is collapsed and owes nothing more.
	if _, err := s.Acknowledge(ctx, id, req, m); err != nil {
		t.Fatal(err)
	}
	n := notices(t, pool, "T1")
	if len(n) != 1 || n[0].Kind != "HANDOFF_REJECTED" || n[0].Recipient != "hr-ann" || n[0].Status != "PENDING" ||
		n[0].Key != "handoff-rejected:"+id+":1" {
		t.Fatalf("one notice to the requester expected: %+v", n)
	}
	// A retry that is rejected again is a new attempt and tells them again.
	if _, err := s.RetryHandoff(ctx, id, domain.RetryRequest{ExpectedVersion: 2}, meta("hr-ann")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acknowledge(ctx, id, domain.AcknowledgeRequest{ExpectedVersion: 3, Outcome: domain.OutcomeRejected, ReasonCode: "WORKER_NOT_FOUND"}, meta("svc-payroll")); err != nil {
		t.Fatal(err)
	}
	if n := notices(t, pool, "T1"); len(n) != 2 {
		t.Fatalf("a second rejection is a second notice: %+v", n)
	}
}

func TestAnAcceptedHandoffOwesNoNotice(t *testing.T) {
	s, pool := setup(t)
	ctx := tctx("T1")
	a := completedAction(t, s, "T1", "ONBOARDING", "onb-2")
	created, _ := s.CreateHandoff(ctx, handoffReq(a), meta("hr-ann"))
	if _, err := s.Acknowledge(ctx, created.Handoff.HandoffID, domain.AcknowledgeRequest{ExpectedVersion: 1, Outcome: domain.OutcomeAccepted, AckRef: "ok"}, meta("svc-payroll")); err != nil {
		t.Fatal(err)
	}
	if n := notices(t, pool, "T1"); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}

func note(tenant, key string) domain.Notification {
	return domain.Notification{TenantID: tenant, LegalEntityID: "E1", Kind: domain.NotifyLeaveEscalation, Key: key,
		RecipientPrincipalID: "hr-contact", Subject: "s", Body: "b", SourceRef: "r", CorrelationID: "c"}
}

func TestEnqueueIsIdempotentAndTenantScoped(t *testing.T) {
	s, pool := setup(t)
	for i := 0; i < 3; i++ {
		added, err := s.EnqueueNotification(context.Background(), note("T1", "k1"))
		if err != nil || added != (i == 0) {
			t.Fatalf("attempt %d: added=%v err=%v", i, added, err)
		}
	}
	// The same key in another tenant is a different notice.
	if added, err := s.EnqueueNotification(context.Background(), note("T2", "k1")); err != nil || !added {
		t.Fatalf("%v %v", added, err)
	}
	if n := notices(t, pool, "T1"); len(n) != 1 {
		t.Fatalf("T1 sees only its own: %+v", n)
	}
	if n := notices(t, pool, "T2"); len(n) != 1 {
		t.Fatalf("T2 sees only its own: %+v", n)
	}
}

func TestClaimRecordsEachOutcome(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	for _, k := range []string{"ok", "later", "never"} {
		if _, err := s.EnqueueNotification(ctx, note("T1", k)); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.ClaimNotifications(ctx, 10, func(_ context.Context, x domain.Notification) (store.DeliveryOutcome, string) {
		switch x.Key {
		case "ok":
			return store.Delivered, ""
		case "later":
			return store.RetryLater, "HTTP_503"
		default:
			return store.GiveUp, "HTTP_400"
		}
	})
	if err != nil || n != 1 {
		t.Fatalf("delivered=%d err=%v", n, err)
	}
	got := map[string]noticeRow{}
	for _, r := range notices(t, pool, "T1") {
		got[r.Key] = r
	}
	if r := got["ok"]; r.Status != "SENT" || r.Attempts != 1 || r.LastError != "" {
		t.Fatalf("ok: %+v", r)
	}
	if r := got["later"]; r.Status != "PENDING" || r.Attempts != 1 || r.LastError != "HTTP_503" || !r.Future {
		t.Fatalf("a transient failure waits and is not tried again at once: %+v", r)
	}
	if r := got["never"]; r.Status != "FAILED" || r.LastError != "HTTP_400" {
		t.Fatalf("never: %+v", r)
	}
	// Nothing is due now: the sent and failed ones are done, the waiting one is not yet due.
	again, err := s.ClaimNotifications(ctx, 10, func(context.Context, domain.Notification) (store.DeliveryOutcome, string) {
		t.Error("nothing should be claimed")
		return store.Delivered, ""
	})
	if err != nil || again != 0 {
		t.Fatalf("%d %v", again, err)
	}
}

func TestRetriesRunOutAndAreRecordedAsFailed(t *testing.T) {
	s, pool := setup(t)
	ctx := context.Background()
	if _, err := s.EnqueueNotification(ctx, note("T1", "stuck")); err != nil {
		t.Fatal(err)
	}
	// Age it to the last attempt, due now.
	tx, _ := pool.Begin(ctx)
	_, _ = tx.Exec(ctx, `SELECT set_config('app.tenant_id','T1',true)`)
	if _, err := tx.Exec(ctx, `UPDATE workforce_notifications SET attempts = $1`, store.MaxNotificationAttempts-1); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit(ctx)
	if _, err := s.ClaimNotifications(ctx, 10, func(context.Context, domain.Notification) (store.DeliveryOutcome, string) {
		return store.RetryLater, "HTTP_403"
	}); err != nil {
		t.Fatal(err)
	}
	r := notices(t, pool, "T1")[0]
	if r.Status != "FAILED" || r.LastError != "RETRIES_EXHAUSTED:HTTP_403" {
		t.Fatalf("%+v", r)
	}
}

func TestEscalationCandidatesAreUnfinishedLeaveStartingSoonWithNoNoticeYet(t *testing.T) {
	s, _ := setup(t)
	ctx := tctx("T1")
	emp := emp
	reg := func(typ, ref string, in time.Duration) *domain.Action {
		due := time.Now().UTC().Add(in)
		a := newAction("E1", typ, ref, "", &due)
		a.EmployeeID = &emp
		return mustRegister(t, s, "T1", a)
	}
	soon := reg("LEAVE", "soon", 48*time.Hour)
	reg("LEAVE", "far", 30*24*time.Hour)
	reg("ONBOARDING", "not-leave", 24*time.Hour)
	done := reg("LEAVE", "done", 24*time.Hour)
	if _, err := s.Transition(ctx, done.ActionID, domain.TransitionRequest{ExpectedVersion: 1, NextState: domain.StateCancelled, Reason: "withdrawn"}, meta("ann")); err != nil {
		t.Fatal(err)
	}
	got, err := s.EscalationCandidates(ctx, "T1", 7, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ActionID != soon.ActionID {
		t.Fatalf("only the unfinished leave action starting soon: %+v", got)
	}
	// Once it has a notice it is no longer a candidate.
	if _, err := s.EnqueueNotification(context.Background(), domain.LeaveEscalationNotice(got[0], "hr-contact", *got[0].DueAt, 2)); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.EscalationCandidates(ctx, "T1", 7, 50); len(again) != 0 {
		t.Fatalf("already escalated: %+v", again)
	}
	// Another tenant sees none of it.
	if other, _ := s.EscalationCandidates(tctx("T2"), "T2", 7, 50); len(other) != 0 {
		t.Fatalf("tenant isolation: %+v", other)
	}
}
