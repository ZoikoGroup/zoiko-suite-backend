package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/obligation-tracking-svc/internal/containment"
	"zoiko.io/obligation-tracking-svc/internal/middleware"
)

// Round 2 Q13, against a real PostgreSQL. The test database is a superuser connection, so row-level security is NOT
// proven here (the store scopes every statement by tenant explicitly as well); the table CHECKs and triggers are.

func containmentStore(t *testing.T) (*containment.Store, *pgxpool.Pool) {
	t.Helper()
	pool := openTestPool(t)
	ctx := context.Background()
	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS legal_containment_audit, legal_containment_switches, legal_tenant_containment_audit, legal_tenant_containment CASCADE`)
	_, file, _, _ := runtime.Caller(0)
	sql, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations/000011_containment_switches.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("apply 000011: %v", err)
	}
	// 000015: tenant-wide containment. Check reads it in the same transaction as the per-entity switches.
	sql15, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations/000015_tenant_wide_containment.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql15)); err != nil {
		t.Fatalf("apply 000015: %v", err)
	}
	// 000017: the cross-tenant SELECT-only scan policies the review-overdue sweep uses (re-applying it is idempotent).
	sql17, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations/000017_withdrawal_review_urgent_escalation_remedy_fulfilment.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql17)); err != nil {
		t.Fatalf("apply 000017: %v", err)
	}
	// 000018 replaces the review guard that 000017 just wrote back (idempotent as well).
	sql18, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations/000018_withdrawal_review_voided_on_resolve.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(sql18)); err != nil {
		t.Fatalf("apply 000018: %v", err)
	}
	return containment.NewStore(pool), pool
}

func tctx(tenant string) context.Context { return middleware.WithTenant(context.Background(), tenant) }

func as(actor string) containment.Audit { return containment.Audit{ActorID: actor, CorrelationID: "corr-" + actor} }

func propose(t *testing.T, s *containment.Store, ctx context.Context, entity string, class containment.CommandClass) *containment.Switch {
	t.Helper()
	sw, err := s.Propose(ctx, containment.ProposeRequest{LegalEntityID: entity, CommandClass: class,
		Purpose: "contain dispute finalization during an incident", ExpiresAt: time.Now().Add(24 * time.Hour)}, as("req-1"))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	return sw
}

func engage(t *testing.T, s *containment.Store, ctx context.Context, entity string, class containment.CommandClass) *containment.Switch {
	t.Helper()
	sw := propose(t, s, ctx, entity, class)
	out, err := s.Approve(ctx, sw.SwitchID, sw.RowVersion, as("appr-1"))
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	return out
}

func wantCoded(t *testing.T, err error, want *containment.Coded) {
	t.Helper()
	var c *containment.Coded
	if !errors.As(err, &c) || c.Code != want.Code {
		t.Fatalf("want %s, got %v", want.Code, err)
	}
}

func isContained(err error) bool {
	var c *containment.ContainedError
	return errors.As(err, &c)
}

func TestContainment_EngageNeedsTwoActors_AndOnlyEngagedBlocks(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := tctx("tenant-a")
	sw := propose(t, s, ctx, "le-1", containment.ClassDisputeFinalization)

	// PROPOSED blocks nothing
	if err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization); err != nil {
		t.Fatalf("a proposal blocked a command: %v", err)
	}
	// the requester cannot approve their own request
	_, err := s.Approve(ctx, sw.SwitchID, sw.RowVersion, as("req-1"))
	wantCoded(t, err, containment.ErrSelfApproval)
	if err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization); err != nil {
		t.Fatalf("a self-approval engaged the switch: %v", err)
	}
	outboxTypes := func() []string {
		rows, err := pool.Query(context.Background(), `SELECT event_type FROM outbox_events WHERE aggregate_id=$1 ORDER BY created_at, outbox_event_id`, sw.SwitchID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var e string
			_ = rows.Scan(&e)
			out = append(out, e)
		}
		return out
	}
	if got := outboxTypes(); len(got) != 1 || got[0] != "containment.switch.requested" {
		t.Fatalf("a refused approval must leave no engaged event: %v", got)
	}
	// ... and the database refuses it too, for a caller that bypasses the store
	_, err = pool.Exec(context.Background(), `UPDATE legal_containment_switches SET status='ENGAGED', approved_by=requested_by, approved_at=now() WHERE switch_id=$1`, sw.SwitchID)
	if err == nil {
		t.Fatal("database accepted approver == requester")
	}

	out, err := s.Approve(ctx, sw.SwitchID, sw.RowVersion, as("appr-1"))
	if err != nil || out.Status != containment.StatusEngaged || out.RowVersion != sw.RowVersion+1 || out.ApprovedBy == nil || *out.ApprovedBy != "appr-1" {
		t.Fatalf("approve: %v %+v", err, out)
	}
	if err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization); !isContained(err) {
		t.Fatalf("an engaged switch did not block: %v", err)
	}
	// reads still work while contained
	if got, err := s.Get(ctx, sw.SwitchID); err != nil || got.Status != containment.StatusEngaged {
		t.Fatalf("read while contained: %v", err)
	}
	if list, err := s.List(ctx, "le-1"); err != nil || len(list) != 1 {
		t.Fatalf("list while contained: %v %d", err, len(list))
	}
	if got := outboxTypes(); len(got) != 2 || got[1] != "containment.switch.engaged" {
		t.Fatalf("the engage must be monitored through the outbox: %v", got)
	}
	hist, err := s.History(ctx, sw.SwitchID)
	if err != nil || len(hist) != 2 || hist[0].Action != "REQUESTED" || hist[1].Action != "ENGAGED" || hist[1].ActorID != "appr-1" {
		t.Fatalf("audit trail: %v %+v", err, hist)
	}
}

func TestContainment_ScopedByTenantEntityAndClass(t *testing.T) {
	s, _ := containmentStore(t)
	engage(t, s, tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization)
	if err := s.Check(tctx("tenant-a"), "le-1", containment.ClassDisputeFinalization); !isContained(err) {
		t.Fatalf("own scope not contained: %v", err)
	}
	for name, c := range map[string]func() error{
		"other tenant": func() error { return s.Check(tctx("tenant-b"), "le-1", containment.ClassDisputeFinalization) },
		"other entity": func() error { return s.Check(tctx("tenant-a"), "le-2", containment.ClassDisputeFinalization) },
	} {
		if err := c(); err != nil {
			t.Fatalf("%s was contained: %v", name, err)
		}
	}
	// another tenant cannot see or move the switch
	list, _ := s.List(tctx("tenant-b"), "le-1")
	if len(list) != 0 {
		t.Fatal("tenant-b listed tenant-a's switch")
	}
}

func TestContainment_ConfigurationUnavailable_DeniesNeverAllows(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := tctx("tenant-a")
	for name, err := range map[string]error{
		"no tenant":      s.Check(context.Background(), "le-1", containment.ClassDisputeFinalization),
		"no entity":      s.Check(ctx, "", containment.ClassDisputeFinalization),
		"unknown class":  s.Check(ctx, "le-1", containment.CommandClass("OTHER")),
		"nil store":      (*containment.Store)(nil).Check(ctx, "le-1", containment.ClassDisputeFinalization),
		"store no pool":  containment.NewStore(nil).Check(ctx, "le-1", containment.ClassDisputeFinalization),
	} {
		wantCoded(t, err, containment.ErrUnavailable)
		_ = name
	}
	// the table cannot be read
	if _, err := pool.Exec(context.Background(), `ALTER TABLE legal_containment_switches RENAME TO legal_containment_switches_x`); err != nil {
		t.Fatal(err)
	}
	err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization)
	_, _ = pool.Exec(context.Background(), `ALTER TABLE legal_containment_switches_x RENAME TO legal_containment_switches`)
	wantCoded(t, err, containment.ErrUnavailable)
	// the pool is gone
	s2, pool2 := containmentStore(t)
	pool2.Close()
	wantCoded(t, s2.Check(ctx, "le-1", containment.ClassDisputeFinalization), containment.ErrUnavailable)
}

func TestContainment_StaleAndMissingVersion(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := tctx("tenant-a")
	sw := propose(t, s, ctx, "le-1", containment.ClassDisputeFinalization)
	_, err := s.Approve(ctx, sw.SwitchID, 0, as("appr-1"))
	wantCoded(t, err, containment.ErrExpectedVersionRequired)
	_, err = s.Approve(ctx, sw.SwitchID, sw.RowVersion+5, as("appr-1"))
	var cf *containment.ConflictError
	if !errors.As(err, &cf) || cf.Current != sw.RowVersion {
		t.Fatalf("stale version: %v", err)
	}
	if err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization); err != nil {
		t.Fatalf("a refused approval engaged the switch: %v", err)
	}
}

func TestContainment_ConcurrentEngageHasOneWinner(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := tctx("tenant-a")
	var ok, dup atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Propose(ctx, containment.ProposeRequest{LegalEntityID: "le-1", CommandClass: containment.ClassDisputeFinalization,
				Purpose: "contain dispute finalization during an incident", ExpiresAt: time.Now().Add(time.Hour)}, as("req-1"))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, containment.ErrAlreadyOpen):
				dup.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || dup.Load() != 7 {
		t.Fatalf("concurrent propose: %d won, %d refused", ok.Load(), dup.Load())
	}
	// and concurrent approvals of the one proposal: exactly one engages, the rest see a stale version / state
	list, _ := s.List(ctx, "le-1")
	var approved atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.Approve(ctx, list[0].SwitchID, list[0].RowVersion, as("appr-"+string(rune('a'+i)))); err == nil {
				approved.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if approved.Load() != 1 {
		t.Fatalf("concurrent approve: %d succeeded", approved.Load())
	}
}

func TestContainment_RestoreNeedsEvidenceReviewReconciliationAndIndependentActors(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := tctx("tenant-a")
	sw := engage(t, s, ctx, "le-1", containment.ClassDisputeFinalization) // requester req-1, approver appr-1

	// nothing on record: unmet requirements, still contained
	_, err := s.Restore(ctx, sw.SwitchID, sw.RowVersion, "backlog-recon-9", as("restorer-1"))
	wantCoded(t, err, containment.ErrRestoreRequirements)
	// the reviewer must not be an engager
	_, err = s.Review(ctx, sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", as("appr-1"))
	wantCoded(t, err, containment.ErrNotIndependent)
	_, err = s.Review(ctx, sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", as("req-1"))
	wantCoded(t, err, containment.ErrNotIndependent)
	// both references are required
	if _, err = s.Review(ctx, sw.SwitchID, sw.RowVersion, "", "rev-1", as("reviewer-1")); err == nil {
		t.Fatal("review without evidence accepted")
	}
	rv, err := s.Review(ctx, sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", as("reviewer-1"))
	if err != nil || rv.ReviewedBy == nil || *rv.ReviewedBy != "reviewer-1" || rv.RowVersion != sw.RowVersion+1 {
		t.Fatalf("review: %v %+v", err, rv)
	}
	// reconciliation reference is required
	_, err = s.Restore(ctx, sw.SwitchID, rv.RowVersion, "  ", as("restorer-1"))
	wantCoded(t, err, containment.ErrRestoreRequirements)
	// requester, approver and reviewer cannot restore
	for _, actor := range []string{"req-1", "appr-1", "reviewer-1"} {
		_, err = s.Restore(ctx, sw.SwitchID, rv.RowVersion, "backlog-recon-9", as(actor))
		wantCoded(t, err, containment.ErrNotIndependent)
	}
	if err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization); !isContained(err) {
		t.Fatalf("a refused restore lifted the switch: %v", err)
	}
	// the database refuses it as well
	if _, err := pool.Exec(context.Background(), `UPDATE legal_containment_switches SET status='RESTORED', reconciliation_ref='x', restored_by=requested_by, restored_at=now() WHERE switch_id=$1`, sw.SwitchID); err == nil {
		t.Fatal("database accepted restorer == requester")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE legal_containment_switches SET status='RESTORED', restored_by='restorer-1', restored_at=now() WHERE switch_id=$1`, sw.SwitchID); err == nil {
		t.Fatal("database accepted a restore with no reconciliation reference")
	}

	out, err := s.Restore(ctx, sw.SwitchID, rv.RowVersion, "backlog-recon-9", as("restorer-1"))
	if err != nil || out.Status != containment.StatusRestored || out.RestoredBy == nil || *out.RestoredBy != "restorer-1" || out.ReconciliationRef == nil {
		t.Fatalf("restore: %v %+v", err, out)
	}
	if err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization); err != nil {
		t.Fatalf("restored switch still blocks: %v", err)
	}
	// terminal: it cannot be re-engaged or edited, and nothing is deleted
	if _, err := s.Approve(ctx, sw.SwitchID, out.RowVersion, as("appr-2")); err == nil {
		t.Fatal("restored switch moved again")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM legal_containment_switches WHERE switch_id=$1`, sw.SwitchID); err == nil {
		t.Fatal("a switch was deleted")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE legal_containment_audit SET actor_id='x'`); err == nil {
		t.Fatal("audit rows are editable")
	}
	hist, _ := s.History(ctx, sw.SwitchID)
	if len(hist) != 4 || hist[3].Action != "RESTORED" {
		t.Fatalf("audit trail: %+v", hist)
	}
	// a fresh switch may now be proposed for the same scope
	propose(t, s, ctx, "le-1", containment.ClassDisputeFinalization)
}

func TestContainment_ExpiryNeverReleasesAnEngagedSwitch_AndAProposalCannotOutliveItsExpiry(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := tctx("tenant-a")
	sw := engage(t, s, ctx, "le-1", containment.ClassDisputeFinalization)
	// move the deadline into the past directly (the trigger forbids it, so lift the trigger for the fixture only)
	for _, q := range []string{
		`ALTER TABLE legal_containment_switches DISABLE TRIGGER trg_legal_containment_switch_guard`,
		`ALTER TABLE legal_containment_switches DROP CONSTRAINT ck_containment_window`,
		`UPDATE legal_containment_switches SET expires_at = now() - interval '1 hour' WHERE switch_id='` + sw.SwitchID + `'`,
		`ALTER TABLE legal_containment_switches ENABLE TRIGGER trg_legal_containment_switch_guard`,
	} {
		if _, err := pool.Exec(context.Background(), q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization); !isContained(err) {
		t.Fatalf("an expired engaged switch released the command class: %v", err)
	}
	got, _ := s.Get(ctx, sw.SwitchID)
	if !got.OverdueReview || got.Status != containment.StatusEngaged {
		t.Fatalf("expected an overdue engaged switch, got %+v", got)
	}

	// a proposal past its expiry cannot be approved
	p := propose(t, s, ctx, "le-2", containment.ClassDisputeFinalization)
	for _, q := range []string{
		`ALTER TABLE legal_containment_switches DISABLE TRIGGER trg_legal_containment_switch_guard`,
		`UPDATE legal_containment_switches SET expires_at = now() - interval '1 minute' WHERE switch_id='` + p.SwitchID + `'`,
		`ALTER TABLE legal_containment_switches ENABLE TRIGGER trg_legal_containment_switch_guard`,
	} {
		if _, err := pool.Exec(context.Background(), q); err != nil {
			t.Fatal(q, err)
		}
	}
	_, err := s.Approve(ctx, p.SwitchID, p.RowVersion, as("appr-1"))
	wantCoded(t, err, containment.ErrExpired)
	// validation: window, purpose, scope, class
	for name, req := range map[string]containment.ProposeRequest{
		"past":    {LegalEntityID: "le-3", CommandClass: containment.ClassDisputeFinalization, Purpose: "a sufficient purpose", ExpiresAt: time.Now().Add(-time.Minute)},
		"far":     {LegalEntityID: "le-3", CommandClass: containment.ClassDisputeFinalization, Purpose: "a sufficient purpose", ExpiresAt: time.Now().Add(31 * 24 * time.Hour)},
		"purpose": {LegalEntityID: "le-3", CommandClass: containment.ClassDisputeFinalization, Purpose: "short", ExpiresAt: time.Now().Add(time.Hour)},
		"entity":  {LegalEntityID: " ", CommandClass: containment.ClassDisputeFinalization, Purpose: "a sufficient purpose", ExpiresAt: time.Now().Add(time.Hour)},
		"class":   {LegalEntityID: "le-3", CommandClass: "NOPE", Purpose: "a sufficient purpose", ExpiresAt: time.Now().Add(time.Hour)},
	} {
		if _, err := s.Propose(ctx, req, as("req-1")); err == nil {
			t.Fatalf("%s: invalid proposal accepted", name)
		}
	}
}

func TestContainment_CancelOnlyAProposal(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := tctx("tenant-a")
	p := propose(t, s, ctx, "le-1", containment.ClassDisputeFinalization)
	c, err := s.Cancel(ctx, p.SwitchID, p.RowVersion, as("req-1"))
	if err != nil || c.Status != containment.StatusCancelled {
		t.Fatalf("cancel: %v", err)
	}
	e := engage(t, s, ctx, "le-1", containment.ClassDisputeFinalization)
	_, err = s.Cancel(ctx, e.SwitchID, e.RowVersion, as("req-1"))
	wantCoded(t, err, containment.ErrInvalidState)
	if err := s.Check(ctx, "le-1", containment.ClassDisputeFinalization); !isContained(err) {
		t.Fatal("cancelling an engaged switch lifted it")
	}
}
