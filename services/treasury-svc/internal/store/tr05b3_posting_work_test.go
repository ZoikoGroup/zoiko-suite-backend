//go:build integration

package store_test

// Tracker TR-05b3 (SPEC_DEVIATIONS B51; migration 000038) against real Postgres: the posting resumer's queue is kept by
// the database as transfers settle and complete, legs gain evidence and returns are attempted; claims are leased and
// finishes fenced; overdue transfers are alerted once; and it all holds as the application role under FORCE RLS. The
// resumer's decisions are internal/postingresumer's tests, the steps it runs the handler's.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

func tr05b3Key(tenantID, transferID string) domain.PostingWorkKey {
	return domain.PostingWorkKey{TenantID: tenantID, Kind: domain.PostingWorkTransfer, SubjectID: transferID}
}

func tr05b3Work(t *testing.T, s *store.PgStore, k domain.PostingWorkKey) *domain.PostingWork {
	t.Helper()
	w, err := s.GetPostingWork(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func tr05b3Due(t *testing.T, s *store.PgStore) map[domain.PostingWorkKey]bool {
	t.Helper()
	keys, err := s.DuePostingWork(context.Background(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	out := map[domain.PostingWorkKey]bool{}
	for _, k := range keys {
		out[k] = true
	}
	return out
}

func tr05b3Claim(t *testing.T, s *store.PgStore, k domain.PostingWorkKey, owner string, lease time.Duration) *domain.PostingWork {
	t.Helper()
	w, err := s.ClaimPostingWork(context.Background(), k, owner, lease)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func tr05b3Finish(t *testing.T, s *store.PgStore, w *domain.PostingWork, f domain.PostingWorkFinish) bool {
	t.Helper()
	ok, err := s.FinishPostingWork(context.Background(), w, f)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// tr05b3Settled is a submitted cross-entity transfer BNK-07 has reported settled with statement evidence (the debit leg).
func tr05b3Settled(t *testing.T) (*c3, *domain.TreasuryTransfer) {
	t.Helper()
	x := newC3(t)
	tr := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-10"))
	return x, x.get(tr.TransferID)
}

// Settlement queues a cross-entity transfer, due at once and counted from when treasury recorded it (the bank reported
// this one days late); its own steps keep it queued; COMPLETED finishes it. A transfer
// not settled, or not cross-entity, is never queued.
func TestTR05b3_SettlementQueuesTheTransferAndCompletionFinishesIt(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	k := tr05b3Key(x.tenantID, tr.TransferID)
	if w := tr05b3Work(t, testStore, k); w != nil {
		t.Fatalf("queued before settlement: %+v", w)
	}
	x.settle(uuid.NewString(), "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-10"))
	tr = x.get(tr.TransferID)
	w := tr05b3Work(t, testStore, k)
	if w == nil || w.State != domain.PostingWorkPending || w.TransferID != tr.TransferID || w.Attempts != 0 || w.LeaseOwner != "" ||
		time.Since(w.DueSince) > time.Minute || w.NextAttemptAt.After(time.Now()) || w.NudgedAt == nil {
		t.Fatalf("after settlement: %+v (settled %v)", w, tr.SettledAt)
	}
	if !tr05b3Due(t, testStore)[k] {
		t.Fatal("a settled transfer is not due")
	}
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "j-1", domain.PostingResumerActor); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferIntercompanyPaired(x.ctx, x.tenantID, tr.TransferID, "ic-1", domain.PostingResumerActor); err != nil {
		t.Fatal(err)
	}
	due := w.DueSince
	if w := tr05b3Work(t, testStore, k); w.State != domain.PostingWorkPending || !w.DueSince.Equal(due) {
		t.Fatalf("paired, not completed: %+v", w)
	}
	if done, err := testStore.CompleteSettledTransfer(x.ctx, x.tenantID, tr.TransferID); err != nil || done.Status != domain.TransferCompleted {
		t.Fatalf("complete: %v %v", done, err)
	}
	if w := tr05b3Work(t, testStore, k); w.State != domain.PostingWorkDone {
		t.Fatalf("completed: %+v", w)
	}
	if tr05b3Due(t, testStore)[k] {
		t.Fatal("finished work is due")
	}
	same := x.submitted(false)
	x.settle(uuid.NewString(), "settled", same.TransferID, "line-2", "2026-12-10", ds("2026-12-10"))
	if w := tr05b3Work(t, testStore, tr05b3Key(x.tenantID, same.TransferID)); w != nil {
		t.Fatalf("a same-entity transfer was queued: %+v", w)
	}
}

// Finished work that becomes outstanding again (a resubmitted payment settles) starts afresh: due now, counted from now,
// no attempts, not alerted.
func TestTR05b3_FinishedWorkOutstandingAgainStartsAfresh(t *testing.T) {
	x, tr := tr05b3Settled(t)
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_posting_work SET state = 'DONE', attempts = 3, overdue_alerted_at = now(),
		due_since = now() - interval '3 days', next_attempt_at = now() + interval '1 day' WHERE subject_id = $1`, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	recordSettlement(t, x.tenantID, tr.TransferID)
	w := tr05b3Work(t, testStore, tr05b3Key(x.tenantID, tr.TransferID))
	if w.State != domain.PostingWorkPending || w.Attempts != 0 || w.OverdueAlertedAt != nil || time.Since(w.DueSince) > time.Minute ||
		w.NextAttemptAt.After(time.Now()) {
		t.Fatalf("outstanding again: %+v", w)
	}
	// Finished by a write the queue missed (a raw repair), then a step without a new settlement: outstanding again, due now.
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_posting_work SET state = 'DONE', next_attempt_at = now() + interval '1 day'
		WHERE subject_id = $1`, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_transfers SET status = 'LEDGER_POSTED', source_journal_id = 'j-raw' WHERE transfer_id = $1`, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	if got := tr05b3Work(t, testStore, tr05b3Key(x.tenantID, tr.TransferID)); got.State != domain.PostingWorkPending || got.NextAttemptAt.After(time.Now()) {
		t.Fatalf("reopened by a step: %+v", got)
	}
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_transfers SET status = 'SUBMITTED', source_journal_id = '' WHERE transfer_id = $1`, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	w = tr05b3Work(t, testStore, tr05b3Key(x.tenantID, tr.TransferID))
	// While outstanding, another write to the transfer keeps its schedule and its due time.
	held := tr05b3Claim(t, testStore, tr05b3Key(x.tenantID, tr.TransferID), "i", time.Minute)
	tr05b3Finish(t, testStore, held, domain.PostingWorkFinish{Outcome: "held", Delay: time.Hour})
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "j-1", domain.PostingResumerActor); err != nil {
		t.Fatal(err)
	}
	if got := tr05b3Work(t, testStore, tr05b3Key(x.tenantID, tr.TransferID)); got.Attempts != 1 || !got.DueSince.Equal(w.DueSince) ||
		got.NextAttemptAt.Before(time.Now().Add(59*time.Minute)) {
		t.Fatalf("a step reset the schedule: %+v", got)
	}
}

// The Go rule and the database's rule of what is outstanding, and of which return reasons are retried, are the same.
func TestTR05b3_GoAndTheDatabaseAgree(t *testing.T) {
	ctx := context.Background()
	settled := time.Now()
	for _, status := range []string{domain.TransferDraft, domain.TransferPendingApproval, domain.TransferApproved, domain.TransferAuthorized,
		domain.TransferSubmitted, domain.TransferLedgerPosted, domain.TransferIntercompanyPaired, domain.TransferCompleted, domain.TransferReturned,
		domain.TransferRejected, domain.TransferCancelled, ""} {
		for _, cross := range []bool{true, false} {
			for _, at := range []*time.Time{&settled, nil} {
				var db bool
				if err := testPool.QueryRow(ctx, `SELECT treasury_transfer_posting_outstanding($1, $2, $3)`, cross, at, status).Scan(&db); err != nil {
					t.Fatal(err)
				}
				goRule := domain.PostingOutstanding(&domain.TreasuryTransfer{Status: status, IsCrossEntity: cross, SettledAt: at})
				if db != goRule {
					t.Errorf("status %q cross %v settled %v: database %v, Go %v", status, cross, at != nil, db, goRule)
				}
			}
		}
	}
	for _, reason := range []string{domain.PendingBreakdownMissing, domain.PendingFeeBearerUnsupported, domain.PendingFeeWithoutJournal,
		domain.PendingNoOriginalJournal, domain.PendingOriginalUnrecognised, domain.PendingPeriodClosed, domain.PendingPeriodUnavailable,
		domain.PendingMappingMissing, domain.PendingGLRefused, domain.PendingGLUnavailable, domain.PendingICRefused, domain.PendingICUnavailable,
		domain.PendingWorkloadIdentityRefused, domain.PendingWorkloadIdentityUnavailable, "", "gl_unavailable"} {
		var db bool
		if err := testPool.QueryRow(ctx, `SELECT treasury_return_reason_retryable($1)`, reason).Scan(&db); err != nil {
			t.Fatal(err)
		}
		if db != domain.ReturnPendingRetryable(reason) {
			t.Errorf("reason %q: database %v, Go %v", reason, db, domain.ReturnPendingRetryable(reason))
		}
	}
	var null bool
	if err := testPool.QueryRow(ctx, `SELECT treasury_return_reason_retryable(NULL) OR treasury_transfer_posting_outstanding(NULL, NULL, NULL)`).Scan(&null); err != nil || null {
		t.Fatalf("NULL inputs: %v %v", null, err)
	}
}

// One claim wins; the lease keeps the work from everyone else until it lapses; a finish is fenced on its own claim.
func TestTR05b3_TheLeaseFencesTheFinish(t *testing.T) {
	x, tr := tr05b3Settled(t)
	k := tr05b3Key(x.tenantID, tr.TransferID)
	a := tr05b3Claim(t, testStore, k, "instance-a", time.Second)
	if a == nil || !strings.HasPrefix(a.LeaseOwner, "instance-a/") || a.LeaseExpiresAt == nil || a.ClaimedAt == nil {
		t.Fatalf("claim: %+v", a)
	}
	if b := tr05b3Claim(t, testStore, k, "instance-b", time.Minute); b != nil {
		t.Fatalf("a leased item was claimed again: %+v", b)
	}
	if tr05b3Due(t, testStore)[k] {
		t.Fatal("leased work is listed as due")
	}
	forged := *a
	forged.LeaseOwner = "instance-a/forged"
	if tr05b3Finish(t, testStore, &forged, domain.PostingWorkFinish{Outcome: "x", Delay: time.Minute}) {
		t.Fatal("a finish with another claim's token was recorded")
	}
	time.Sleep(1100 * time.Millisecond)
	b := tr05b3Claim(t, testStore, k, "instance-b", time.Minute)
	if b == nil || b.LeaseOwner == a.LeaseOwner {
		t.Fatalf("an expired lease was not taken over: %+v", b)
	}
	if tr05b3Finish(t, testStore, a, domain.PostingWorkFinish{Outcome: "late", Delay: time.Minute}) {
		t.Fatal("the instance that lost its lease recorded its finish")
	}
	if !tr05b3Finish(t, testStore, b, domain.PostingWorkFinish{Outcome: "bank_value_date_required", Detail: strings.Repeat("d", 2000), Delay: time.Hour, Wait: true}) {
		t.Fatal("the lease holder's finish was refused")
	}
	w := tr05b3Work(t, testStore, k)
	if w.Attempts != 1 || w.LastOutcome != "bank_value_date_required" || len(w.LastDetail) != 1000 || w.LeaseOwner != "" ||
		w.LeaseExpiresAt != nil || w.ClaimedAt != nil || w.LastAttemptAt == nil || w.State != domain.PostingWorkPending ||
		w.NextAttemptAt.Before(time.Now().Add(59*time.Minute)) {
		t.Fatalf("after the finish: %+v", w)
	}
	if tr05b3Due(t, testStore)[k] || tr05b3Claim(t, testStore, k, "instance-c", time.Minute) != nil {
		t.Fatal("work is claimable before its next attempt")
	}
}

// A leg's bank evidence makes held work due at once, also when it arrives during an attempt (the finish does not push
// it back by its delay).
func TestTR05b3_LegEvidenceMakesTheTransferDue(t *testing.T) {
	x, tr := tr05b3Settled(t)
	k := tr05b3Key(x.tenantID, tr.TransferID)
	w := tr05b3Claim(t, testStore, k, "i", time.Minute)
	tr05b3Finish(t, testStore, w, domain.PostingWorkFinish{Outcome: "bank_value_date_required", Delay: time.Hour})
	if tr05b3Due(t, testStore)[k] {
		t.Fatal("held work is due")
	}
	c := x.credit(uuid.NewString(), nil)
	if _, _, err := x.link(tr.TransferID, c.settlementID, "ops-9"); err != nil {
		t.Fatal(err)
	}
	if !tr05b3Due(t, testStore)[k] {
		t.Fatalf("the credit leg's evidence did not make it due: %+v", tr05b3Work(t, testStore, k))
	}

	y, tr2 := tr05b3Settled(t)
	k2 := tr05b3Key(y.tenantID, tr2.TransferID)
	w2 := tr05b3Claim(t, testStore, k2, "i", time.Minute)
	c2 := y.credit(uuid.NewString(), nil)
	if _, _, err := y.link(tr2.TransferID, c2.settlementID, "ops-9"); err != nil {
		t.Fatal(err)
	}
	tr05b3Finish(t, testStore, w2, domain.PostingWorkFinish{Outcome: "bank_value_date_required", Delay: time.Hour})
	if got := tr05b3Work(t, testStore, k2); got.NextAttemptAt.After(time.Now()) {
		t.Fatalf("evidence that arrived during the attempt was lost: next attempt %s", got.NextAttemptAt)
	}
}

// A transfer outstanding past the threshold is alerted once, with its event; one inside it is not; the gauge counts it
// until it completes.
func TestTR05b3_AnOverdueTransferIsAlertedOnce(t *testing.T) {
	x, tr := tr05b3Settled(t)
	fresh := x.submitted(true)
	x.settle(uuid.NewString(), "settled", fresh.TransferID, "line-9", "2026-12-10", ds("2026-12-10"))
	if got := x.get(fresh.TransferID); time.Since(*got.SettledAt) < 48*time.Hour {
		t.Fatalf("the fixture should settle days before it is recorded: %v", got.SettledAt)
	}
	k := tr05b3Key(x.tenantID, tr.TransferID)
	w := tr05b3Claim(t, testStore, k, "i", time.Minute)
	tr05b3Finish(t, testStore, w, domain.PostingWorkFinish{Outcome: "leg_value_dates_differ", Delay: time.Hour})
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_posting_work SET due_since = now() - interval '25 hours' WHERE subject_id = $1`, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	if n, err := testStore.CountOverduePostings(x.ctx, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("overdue count: %d %v", n, err)
	}
	got, err := testStore.AlertOverduePostings(x.ctx, 24*time.Hour, 10)
	if err != nil || len(got) != 1 || got[0].TransferID != tr.TransferID || got[0].Status != domain.TransferSubmitted ||
		got[0].Attempts != 1 || got[0].LastOutcome != "leg_value_dates_differ" || got[0].OverdueAfter != 24*time.Hour {
		t.Fatalf("first pass: %+v %v", got, err)
	}
	again, err := testStore.AlertOverduePostings(x.ctx, 24*time.Hour, 10)
	if err != nil || len(again) != 0 {
		t.Fatalf("second pass alerted again: %+v %v", again, err)
	}
	if n := x.outboxCount(tr.TransferID, tr16Prefix+"became-posting-overdue"); n != 1 {
		t.Fatalf("%d became-posting-overdue events", n)
	}
	if n := x.outboxCount(fresh.TransferID, tr16Prefix+"became-posting-overdue"); n != 0 {
		t.Fatal("a transfer inside the threshold was alerted")
	}
	var actor, outcome, since string
	var after int
	if err := testPool.QueryRow(x.ctx, `SELECT p->>'actorid', p->'data'->>'last_outcome', p->'data'->>'overdue_since', (p->'data'->>'overdue_after_seconds')::int
		FROM (SELECT convert_from(payload, 'UTF8')::jsonb p FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = $2) e`,
		tr.TransferID, tr16Prefix+"became-posting-overdue").Scan(&actor, &outcome, &since, &after); err != nil {
		t.Fatal(err)
	}
	if actor != domain.PostingResumerActor || outcome != "leg_value_dates_differ" || since == "" || after != 86400 {
		t.Fatalf("event: actor %q outcome %q since %q after %d", actor, outcome, since, after)
	}
	if w := tr05b3Work(t, testStore, k); w.OverdueAlertedAt == nil {
		t.Fatal("the alert was not recorded")
	}
	// Alerted work is still worked; it stays counted until it completes.
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "j-1", domain.PostingResumerActor); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferIntercompanyPaired(x.ctx, x.tenantID, tr.TransferID, "ic-1", domain.PostingResumerActor); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.CompleteSettledTransfer(x.ctx, x.tenantID, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	if n, err := testStore.CountOverduePostings(x.ctx, 24*time.Hour); err != nil || n != 0 {
		t.Fatalf("overdue count after completion: %d %v", n, err)
	}
	// Bounded: two overdue, limit one, one per pass.
	y, a := tr05b3Settled(t)
	b := y.submitted(true)
	y.settle(uuid.NewString(), "settled", b.TransferID, "line-3", "2026-12-10", ds("2026-12-10"))
	if _, err := testPool.Exec(y.ctx, `UPDATE treasury_posting_work SET due_since = now() - interval '2 days' WHERE subject_id IN ($1, $2)`, a.TransferID, b.TransferID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if got, err := testStore.AlertOverduePostings(y.ctx, 24*time.Hour, 1); err != nil || len(got) != 1 {
			t.Fatalf("bounded pass %d: %+v %v", i, got, err)
		}
	}
}

// A return pending on an outage is retried in the name of the person who last ran it; on any other reason it waits for
// a person; a person's attempt starts the retries afresh; the resumer's attempt names that person as accountable and
// never someone else; RECONCILED finishes it.
func TestTR05b3_ReturnCorrectionsAreQueuedForTheirPerson(t *testing.T) {
	x, tr, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	k := domain.PostingWorkKey{TenantID: x.tenantID, Kind: domain.PostingWorkReturn, SubjectID: r.ReturnID}
	outcome := func(actor, accountable, reason, journal string) (*domain.TransferReturn, error) {
		return testStore.RecordReturnCorrectionOutcome(x.ctx, domain.ReturnCorrectionOutcome{TenantID: x.tenantID, TransferID: tr.TransferID,
			ReturnID: r.ReturnID, ActorPrincipalID: actor, AccountableActorID: accountable, PendingReason: reason, PendingDetail: "because",
			CorrectionJournalID: journal, IntercompanyCorrectionID: map[bool]string{true: "icc-1"}[journal != ""]})
	}
	got, err := outcome("controller-1", "", domain.PendingGLUnavailable, "")
	if err != nil || got.CorrectionAccountableBy != "controller-1" {
		t.Fatalf("a person's attempt: %+v %v", got, err)
	}
	w := tr05b3Work(t, testStore, k)
	if w == nil || w.State != domain.PostingWorkPending || w.AccountableActor != "controller-1" || w.TransferID != tr.TransferID ||
		w.NextAttemptAt.After(time.Now()) {
		t.Fatalf("pending on an outage: %+v", w)
	}
	w = tr05b3Claim(t, testStore, k, "i", time.Minute)
	tr05b3Finish(t, testStore, w, domain.PostingWorkFinish{Outcome: "pending_gl_unavailable", Delay: time.Hour})
	// A finish asking to wait parks a return for a person (and a transfer never: see below).
	w = tr05b3Claim(t, testStore, k, "i", time.Minute)
	if w != nil {
		t.Fatal("claimed before its next attempt")
	}
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_posting_work SET next_attempt_at = now() WHERE subject_id = $1`, r.ReturnID); err != nil {
		t.Fatal(err)
	}
	w = tr05b3Claim(t, testStore, k, "i", time.Minute)
	tr05b3Finish(t, testStore, w, domain.PostingWorkFinish{Outcome: "accountable_actor_not_authorized", Delay: time.Hour, Wait: true})
	if got := tr05b3Work(t, testStore, k); got.State != domain.PostingWorkWaiting || got.Attempts != 2 {
		t.Fatalf("asked to wait: %+v", got)
	}
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_posting_work SET state = 'PENDING', attempts = 1, next_attempt_at = now() + interval '1 hour'
		WHERE subject_id = $1`, r.ReturnID); err != nil {
		t.Fatal(err)
	}
	if _, err := outcome(domain.PostingResumerActor, "controller-1", domain.PendingICUnavailable, ""); err != nil {
		t.Fatal(err)
	}
	if w := tr05b3Work(t, testStore, k); w.Attempts != 1 || w.AccountableActor != "controller-1" || w.State != domain.PostingWorkPending ||
		w.NextAttemptAt.Before(time.Now().Add(59*time.Minute)) {
		t.Fatalf("the resumer's own attempt reset the queue: %+v", w)
	}
	data := tr05d4cEventData(t, r.ReturnID, "correction-blocked")
	if last := data[len(data)-1]; last["by"] != domain.PostingResumerActor {
		t.Fatalf("the resumer's attempt event: %+v", last)
	}
	var accountable string
	if err := testPool.QueryRow(x.ctx, `SELECT p->'data'->>'correction_accountable_by' FROM (SELECT convert_from(payload, 'UTF8')::jsonb p, created_at
		FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = $2) e ORDER BY created_at DESC LIMIT 1`,
		r.ReturnID, "com.zoikosuite.treasury.transfer-return.correction-blocked").Scan(&accountable); err != nil || accountable != "controller-1" {
		t.Fatalf("the event's accountable person: %q %v", accountable, err)
	}
	// The resumer never acts without a person, nor for another system actor.
	if _, err := outcome(domain.PostingResumerActor, "", domain.PendingGLUnavailable, ""); err == nil {
		t.Fatal("a resumer attempt without an accountable person was recorded")
	}
	if _, err := outcome(domain.PostingResumerActor, "system:other", domain.PendingGLUnavailable, ""); err == nil {
		t.Fatal("a resumer attempt accountable to a system actor was recorded")
	}
	// Another person's attempt names them and starts afresh; a reason a person must deal with waits.
	if _, err := outcome("controller-2", "", domain.PendingPeriodClosed, ""); err != nil {
		t.Fatal(err)
	}
	if w := tr05b3Work(t, testStore, k); w.State != domain.PostingWorkWaiting || w.AccountableActor != "controller-2" || w.Attempts != 0 {
		t.Fatalf("waiting for a person: %+v", w)
	}
	if tr05b3Due(t, testStore)[k] {
		t.Fatal("work waiting for a person is due")
	}
	if _, err := outcome("controller-2", "", domain.PendingWorkloadIdentityUnavailable, ""); err != nil {
		t.Fatal(err)
	}
	if w := tr05b3Work(t, testStore, k); w.State != domain.PostingWorkPending || !tr05b3Due(t, testStore)[k] {
		t.Fatalf("back on an outage: %+v", w)
	}
	// A writer that predates correction_accountable_by still names the person who attempted.
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_transfer_returns SET correction_attempts = correction_attempts + 1, correction_attempted_at = now(),
		correction_attempted_by = 'controller-3', correction_accountable_by = NULL WHERE return_id = $1`, r.ReturnID); err != nil {
		t.Fatal(err)
	}
	if w := tr05b3Work(t, testStore, k); w.AccountableActor != "controller-3" || w.Attempts != 0 {
		t.Fatalf("an older writer's attempt: %+v", w)
	}
	// Back from waiting on an attempt that is not a person's (here written by hand, as the resumer would): due at once.
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_posting_work SET state = 'WAITING', next_attempt_at = now() + interval '1 day' WHERE subject_id = $1`, r.ReturnID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(x.ctx, `UPDATE treasury_transfer_returns SET correction_pending_reason = 'IC_UNAVAILABLE', correction_attempts = correction_attempts + 1,
		correction_attempted_at = now(), correction_attempted_by = 'system:x', correction_accountable_by = 'controller-3' WHERE return_id = $1`, r.ReturnID); err != nil {
		t.Fatal(err)
	}
	if w := tr05b3Work(t, testStore, k); w.State != domain.PostingWorkPending || w.NextAttemptAt.After(time.Now()) {
		t.Fatalf("back from waiting: %+v", w)
	}
	if done, err := outcome(domain.PostingResumerActor, "controller-2", "", "jc-1"); err != nil || done.Status != domain.ReturnReconciled ||
		done.CorrectionAccountableBy != "controller-2" || done.CorrectionAttemptedBy != domain.PostingResumerActor {
		t.Fatalf("reconciled by the resumer: %+v %v", done, err)
	}
	if w := tr05b3Work(t, testStore, k); w.State != domain.PostingWorkDone {
		t.Fatalf("reconciled: %+v", w)
	}
}

// What the database refuses, whoever writes.
func TestTR05b3_TheDatabaseHoldsTheRules(t *testing.T) {
	x, tr := tr05b3Settled(t)
	ctx := x.ctx
	if _, err := testPool.Exec(ctx, `DELETE FROM treasury_posting_work WHERE subject_id = $1`, tr.TransferID); err == nil ||
		!strings.Contains(err.Error(), "never deleted") {
		t.Errorf("delete: %v", err)
	}
	for name, q := range map[string]string{
		"another subject":    `UPDATE treasury_posting_work SET subject_id = gen_random_uuid() WHERE subject_id = $1`,
		"another tenant":     `UPDATE treasury_posting_work SET tenant_id = 'other' WHERE subject_id = $1`,
		"a waiting transfer": `UPDATE treasury_posting_work SET state = 'WAITING' WHERE subject_id = $1`,
		"an unknown state":   `UPDATE treasury_posting_work SET state = 'LOST' WHERE subject_id = $1`,
		"half a lease":       `UPDATE treasury_posting_work SET lease_owner = 'i' WHERE subject_id = $1`,
		"a blank lease":      `UPDATE treasury_posting_work SET lease_owner = ' ', lease_expires_at = now(), claimed_at = now() WHERE subject_id = $1`,
		"negative attempts":  `UPDATE treasury_posting_work SET attempts = -1 WHERE subject_id = $1`,
		"a transfer's actor": `UPDATE treasury_posting_work SET accountable_actor = 'p-1' WHERE subject_id = $1`,
	} {
		if _, err := testPool.Exec(ctx, q, tr.TransferID); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
	if _, err := testPool.Exec(ctx, `UPDATE treasury_posting_work SET overdue_alerted_at = now() WHERE subject_id = $1`, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	for name, q := range map[string]string{
		"rewriting the alert":                               `UPDATE treasury_posting_work SET overdue_alerted_at = now() + interval '1 hour' WHERE subject_id = $1`,
		"clearing the alert":                                `UPDATE treasury_posting_work SET overdue_alerted_at = NULL WHERE subject_id = $1`,
		"clearing it with a new due time while outstanding": `UPDATE treasury_posting_work SET overdue_alerted_at = NULL, due_since = now() WHERE subject_id = $1`,
	} {
		if _, err := testPool.Exec(ctx, q, tr.TransferID); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
	// Return rows: a system actor is never accountable.
	y, rt, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	if _, err := testStore.RecordReturnCorrectionOutcome(y.ctx, domain.ReturnCorrectionOutcome{TenantID: y.tenantID, TransferID: rt.TransferID,
		ReturnID: r.ReturnID, ActorPrincipalID: "controller-1", PendingReason: domain.PendingGLUnavailable, PendingDetail: "d"}); err != nil {
		t.Fatal(err)
	}
	for name, q := range map[string]string{
		"a system accountable actor":                 `UPDATE treasury_posting_work SET accountable_actor = 'system:x' WHERE subject_id = $1`,
		"a blank accountable actor":                  `UPDATE treasury_posting_work SET accountable_actor = ' ' WHERE subject_id = $1`,
		"an alert on a return":                       `UPDATE treasury_posting_work SET overdue_alerted_at = now() WHERE subject_id = $1`,
		"a return accountable to system":             `UPDATE treasury_transfer_returns SET correction_accountable_by = 'system:x' WHERE return_id = $1`,
		"a person accountable for another's attempt": `UPDATE treasury_transfer_returns SET correction_accountable_by = 'controller-9' WHERE return_id = $1`,
		"a system attempt for no one": `UPDATE treasury_transfer_returns SET correction_attempts = correction_attempts + 1, correction_attempted_at = now(),
			correction_attempted_by = 'system:x', correction_accountable_by = NULL WHERE return_id = $1`,
	} {
		if _, err := testPool.Exec(ctx, q, r.ReturnID); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
	if _, err := testPool.Exec(ctx, `UPDATE treasury_transfer_returns SET correction_attempts = correction_attempts + 1, correction_attempted_at = now(),
		correction_attempted_by = 'system:x', correction_accountable_by = 'controller-1' WHERE return_id = $1`, r.ReturnID); err != nil {
		t.Fatalf("a system attempt for its person was refused: %v", err)
	}
}

// As the application role (no superuser, no RLS bypass): the triggers keep the queue as requests write; the resumer finds
// due and overdue work across tenants through its named scan, and claims, finishes and alerts each item in its tenant; a
// tenant sees and changes only its own rows, and the scan reads only.
func TestTR05b3_TheQueueWorksUnderRLSAsTheApplicationRole(t *testing.T) {
	ctx := context.Background()
	for _, stmt := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr04_app') THEN
			CREATE ROLE tr04_app LOGIN PASSWORD 'tr04' NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`GRANT USAGE ON SCHEMA public TO tr04_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tr04_app`,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO tr04_app`,
	} {
		if _, err := testPool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testPool.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = "tr04_app", "tr04"
	appPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer appPool.Close()
	app := store.New(appPool, zap.NewNop(), store.WithEventRegion("uk"))

	x, a := tr05b3Settled(t)
	// A second tenant (newC3 cleans tables, so it is made by hand here).
	other := uuid.NewString()
	otherKey := tr05b3Key(other, uuid.NewString())
	// Its row is written with the triggers off: there is no transfer behind it, only work to be found.
	tr05d3Raw(t, `INSERT INTO treasury_posting_work (tenant_id, kind, subject_id, transfer_id, due_since)
		VALUES ('`+other+`', 'TRANSFER_POSTING', '`+otherKey.SubjectID+`', '`+otherKey.SubjectID+`', now())`)
	ka := tr05b3Key(x.tenantID, a.TransferID)
	due := tr05b3Due(t, app)
	if !due[ka] || !due[otherKey] {
		t.Fatalf("the application role's scan found %v", due)
	}
	if w := tr05b3Work(t, app, domain.PostingWorkKey{TenantID: x.tenantID, Kind: otherKey.Kind, SubjectID: otherKey.SubjectID}); w != nil {
		t.Fatal("a tenant read another tenant's work")
	}
	var visible int
	if err := app.InTx(ctx, x.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM treasury_posting_work`).Scan(&visible)
	}); err != nil || visible != 1 {
		t.Fatalf("a tenant sees %d rows without a filter: %v", visible, err)
	}
	var n int64
	err = app.InTx(ctx, x.tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE treasury_posting_work SET next_attempt_at = now() + interval '1 day' WHERE subject_id::text = $1`, otherKey.SubjectID)
		n = tag.RowsAffected()
		return err
	})
	if err != nil || n != 0 {
		t.Fatalf("a tenant changed another tenant's work: %d %v", n, err)
	}
	scanTx, err := appPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanTx.Exec(ctx, `SELECT set_config('app.treasury_posting_scan', 'true', true)`); err != nil {
		t.Fatal(err)
	}
	tag, err := scanTx.Exec(ctx, `UPDATE treasury_posting_work SET next_attempt_at = now() + interval '1 day'`)
	_ = scanTx.Rollback(ctx)
	if err != nil || tag.RowsAffected() != 0 {
		t.Fatalf("the scan changed rows: %v %v", tag, err)
	}
	// Claim, finish and alert, each in the row's tenant.
	w := tr05b3Claim(t, app, ka, "app", time.Minute)
	if w == nil || !tr05b3Finish(t, app, w, domain.PostingWorkFinish{Outcome: "bank_value_date_required", Delay: time.Hour}) {
		t.Fatalf("the application role's claim/finish: %+v", w)
	}
	if _, err := testPool.Exec(ctx, `UPDATE treasury_posting_work SET due_since = now() - interval '2 days' WHERE subject_id = $1`, a.TransferID); err != nil {
		t.Fatal(err)
	}
	if got, err := app.AlertOverduePostings(ctx, 24*time.Hour, 10); err != nil || len(got) != 1 || got[0].TransferID != a.TransferID {
		t.Fatalf("the application role's overdue pass: %+v %v", got, err)
	}
	if n, err := app.CountOverduePostings(ctx, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("the application role's overdue count: %d %v", n, err)
	}
	// The triggers run as the writer, under its tenant: a request's steps finish the work.
	if _, err := app.MarkTransferLedgerPosted(svcmiddleware.WithTenant(ctx, x.tenantID), x.tenantID, a.TransferID, "j-1", domain.PostingResumerActor); err != nil {
		t.Fatal(err)
	}
	if _, err := app.MarkTransferIntercompanyPaired(svcmiddleware.WithTenant(ctx, x.tenantID), x.tenantID, a.TransferID, "ic-1", domain.PostingResumerActor); err != nil {
		t.Fatal(err)
	}
	if _, err := app.CompleteSettledTransfer(svcmiddleware.WithTenant(ctx, x.tenantID), x.tenantID, a.TransferID); err != nil {
		t.Fatal(err)
	}
	if w := tr05b3Work(t, app, ka); w.State != domain.PostingWorkDone {
		t.Fatalf("completed as the application role: %+v", w)
	}
}

// 000038 backfills work outstanding before it; its down drops the queue, and is refused once the resumer has made a
// return correction attempt (also when the tables' owner runs it without an RLS bypass); down/up/up is clean.
func TestTR05b3_MigrationBackfillsAndDownAndUp(t *testing.T) {
	y, rt, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	if _, err := testStore.RecordReturnCorrectionOutcome(y.ctx, domain.ReturnCorrectionOutcome{TenantID: y.tenantID, TransferID: rt.TransferID,
		ReturnID: r.ReturnID, ActorPrincipalID: "controller-1", PendingReason: domain.PendingPeriodClosed, PendingDetail: "d"}); err != nil {
		t.Fatal(err)
	}
	tr := y.submitted(true)
	recordSettlement(t, y.tenantID, tr.TransferID)
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000038_posting_resumer.down.sql"), read("000038_posting_resumer.up.sql")
	bg := context.Background()
	run := func(stmts ...string) error {
		tx, err := testPool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(bg) //nolint:errcheck // never committed
		for _, q := range stmts {
			if _, err := tx.Exec(bg, q); err != nil {
				return err
			}
		}
		return nil
	}
	backfilled := `DO $$ BEGIN
		IF (SELECT count(*) FROM treasury_posting_work WHERE kind = 'TRANSFER_POSTING' AND state = 'PENDING' AND subject_id = '` + tr.TransferID + `'
		      AND due_since = (SELECT settled_at FROM treasury_transfers WHERE transfer_id = '` + tr.TransferID + `')) <> 1
		   OR (SELECT count(*) FROM treasury_posting_work WHERE kind = 'RETURN_CORRECTION' AND state = 'WAITING' AND subject_id = '` + r.ReturnID + `'
		      AND accountable_actor = 'controller-1') <> 1
		   OR (SELECT correction_accountable_by FROM treasury_transfer_returns WHERE return_id = '` + r.ReturnID + `') <> 'controller-1' THEN
			RAISE EXCEPTION 'not backfilled';
		END IF; END $$`
	dropped := `DO $$ BEGIN IF to_regclass('treasury_posting_work') IS NOT NULL THEN RAISE EXCEPTION 'still there'; END IF; END $$`
	if err := run(down, dropped, up, backfilled, down, up); err != nil {
		t.Fatalf("down/up backfill: %v", err)
	}
	if _, err := testStore.RecordReturnCorrectionOutcome(y.ctx, domain.ReturnCorrectionOutcome{TenantID: y.tenantID, TransferID: rt.TransferID,
		ReturnID: r.ReturnID, ActorPrincipalID: domain.PostingResumerActor, AccountableActorID: "controller-1",
		PendingReason: domain.PendingGLUnavailable, PendingDetail: "d"}); err != nil {
		t.Fatal(err)
	}
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000038 down refused") {
		t.Fatalf("down after a resumer attempt: %v", err)
	}
	if _, err := testPool.Exec(bg, `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr05b3_owner') THEN
		CREATE ROLE tr05b3_owner NOSUPERUSER NOBYPASSRLS; END IF; END $$`); err != nil {
		t.Fatal(err)
	}
	asOwner := []string{`ALTER TABLE treasury_transfer_returns OWNER TO tr05b3_owner`, `SET LOCAL ROLE tr05b3_owner`, down}
	if err := run(asOwner...); err == nil || !strings.Contains(err.Error(), "000038 down refused") {
		t.Fatalf("down as the owner after a resumer attempt: %v", err)
	}
}
