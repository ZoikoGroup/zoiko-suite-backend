package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/middleware"
)

// Round 2 Q13 base containment, against a real PostgreSQL (TEST_DATABASE_URL). The test database is a superuser connection, so row-level security is NOT
// proven here (the store scopes every statement by tenant explicitly as well); the table CHECKs and triggers are.

// containmentStore replays every migration (000018 included) on a fresh schema.
func containmentStore(t *testing.T) (*containment.Store, *pgxpool.Pool) {
	t.Helper()
	pool := freshTestDB(t)
	return containment.NewStore(pool), pool
}

func ctxTenant(tenant string) context.Context {
	return middleware.WithTenant(context.Background(), tenant)
}

func ctActor(actor string) containment.Audit {
	return containment.Audit{ActorID: actor, CorrelationID: "corr-" + actor}
}

func ctPropose(t *testing.T, s *containment.Store, ctx context.Context, entity string, class containment.CommandClass) *containment.Switch {
	t.Helper()
	sw, err := s.Propose(ctx, containment.ProposeRequest{LegalEntityID: entity, CommandClass: class,
		Purpose: "contain voting during an incident", ExpiresAt: time.Now().Add(24 * time.Hour)}, ctActor("req-1"))
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	return sw
}

func ctEngage(t *testing.T, s *containment.Store, ctx context.Context, entity string, class containment.CommandClass) *containment.Switch {
	t.Helper()
	sw := ctPropose(t, s, ctx, entity, class)
	out, err := s.Approve(ctx, sw.SwitchID, sw.RowVersion, ctActor("appr-1"))
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	return out
}

func ctWantCoded(t *testing.T, err error, want *containment.Coded) {
	t.Helper()
	var c *containment.Coded
	if !errors.As(err, &c) || c.Code != want.Code {
		t.Fatalf("want %s, got %v", want.Code, err)
	}
}

func ctIsContained(err error) bool {
	var c *containment.ContainedError
	return errors.As(err, &c)
}

func TestPgContainment_EngageNeedsTwoActors_AndOnlyEngagedBlocks(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	sw := ctPropose(t, s, ctx, "le-1", containment.ClassPermitEvidenceVerification)

	// PROPOSED blocks nothing
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); err != nil {
		t.Fatalf("a proposal blocked a command: %v", err)
	}
	// the requester cannot approve their own request
	_, err := s.Approve(ctx, sw.SwitchID, sw.RowVersion, ctActor("req-1"))
	ctWantCoded(t, err, containment.ErrSelfApproval)
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); err != nil {
		t.Fatalf("a self-approval engaged the switch: %v", err)
	}
	// ... and the database refuses it too, for a caller that bypasses the store
	_, err = pool.Exec(context.Background(), `UPDATE legal_containment_switches SET status='ENGAGED', approved_by=requested_by, approved_at=now() WHERE switch_id=$1`, sw.SwitchID)
	if err == nil {
		t.Fatal("database accepted approver == requester")
	}

	out, err := s.Approve(ctx, sw.SwitchID, sw.RowVersion, ctActor("appr-1"))
	if err != nil || out.Status != containment.StatusEngaged || out.RowVersion != sw.RowVersion+1 || out.ApprovedBy == nil || *out.ApprovedBy != "appr-1" {
		t.Fatalf("approve: %v %+v", err, out)
	}
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); !ctIsContained(err) {
		t.Fatalf("an engaged switch did not block: %v", err)
	}
	// reads still work while contained
	if got, err := s.Get(ctx, sw.SwitchID); err != nil || got.Status != containment.StatusEngaged {
		t.Fatalf("read while contained: %v", err)
	}
	if list, err := s.List(ctx, "le-1"); err != nil || len(list) != 1 {
		t.Fatalf("list while contained: %v %d", err, len(list))
	}
	hist, err := s.History(ctx, sw.SwitchID)
	if err != nil || len(hist) != 2 || hist[0].Action != "REQUESTED" || hist[1].Action != "ENGAGED" || hist[1].ActorID != "appr-1" {
		t.Fatalf("audit trail: %v %+v", err, hist)
	}
}

func TestPgContainment_ScopedByTenantEntityAndClass(t *testing.T) {
	s, _ := containmentStore(t)
	ctEngage(t, s, ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification)
	if err := s.Check(ctxTenant("tenant-a"), "le-1", containment.ClassPermitEvidenceVerification); !ctIsContained(err) {
		t.Fatalf("own scope not contained: %v", err)
	}
	for name, c := range map[string]func() error{
		"other tenant": func() error {
			return s.Check(ctxTenant("tenant-b"), "le-1", containment.ClassPermitEvidenceVerification)
		},
		"other entity": func() error {
			return s.Check(ctxTenant("tenant-a"), "le-2", containment.ClassPermitEvidenceVerification)
		},
		"other class": func() error { return s.Check(ctxTenant("tenant-a"), "le-1", containment.ClassPermitConflictResolution) },
	} {
		if err := c(); err != nil {
			t.Fatalf("%s was contained: %v", name, err)
		}
	}
	// another tenant cannot see or move the switch
	list, _ := s.List(ctxTenant("tenant-b"), "le-1")
	if len(list) != 0 {
		t.Fatal("tenant-b listed tenant-a's switch")
	}
}

func TestPgContainment_ConfigurationUnavailable_DeniesNeverAllows(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	for name, err := range map[string]error{
		"no tenant":     s.Check(context.Background(), "le-1", containment.ClassPermitConflictResolution),
		"no entity":     s.Check(ctx, "", containment.ClassPermitConflictResolution),
		"unknown class": s.Check(ctx, "le-1", containment.CommandClass("OTHER")),
		"nil store":     (*containment.Store)(nil).Check(ctx, "le-1", containment.ClassPermitConflictResolution),
		"store no pool": containment.NewStore(nil).Check(ctx, "le-1", containment.ClassPermitConflictResolution),
	} {
		ctWantCoded(t, err, containment.ErrUnavailable)
		_ = name
	}
	// the table cannot be read
	if _, err := pool.Exec(context.Background(), `ALTER TABLE legal_containment_switches RENAME TO legal_containment_switches_x`); err != nil {
		t.Fatal(err)
	}
	err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution)
	_, _ = pool.Exec(context.Background(), `ALTER TABLE legal_containment_switches_x RENAME TO legal_containment_switches`)
	ctWantCoded(t, err, containment.ErrUnavailable)
	// the pool is gone
	s2, pool2 := containmentStore(t)
	pool2.Close()
	ctWantCoded(t, s2.Check(ctx, "le-1", containment.ClassPermitConflictResolution), containment.ErrUnavailable)
}

func TestPgContainment_StaleAndMissingVersion(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	sw := ctPropose(t, s, ctx, "le-1", containment.ClassPermitConflictResolution)
	_, err := s.Approve(ctx, sw.SwitchID, 0, ctActor("appr-1"))
	ctWantCoded(t, err, containment.ErrExpectedVersionRequired)
	_, err = s.Approve(ctx, sw.SwitchID, sw.RowVersion+5, ctActor("appr-1"))
	var cf *containment.ConflictError
	if !errors.As(err, &cf) || cf.Current != sw.RowVersion {
		t.Fatalf("stale version: %v", err)
	}
	if err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution); err != nil {
		t.Fatalf("a refused approval engaged the switch: %v", err)
	}
}

func TestPgContainment_ConcurrentEngageHasOneWinner(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	var ok, dup atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Propose(ctx, containment.ProposeRequest{LegalEntityID: "le-1", CommandClass: containment.ClassPermitEvidenceVerification,
				Purpose: "contain voting during an incident", ExpiresAt: time.Now().Add(time.Hour)}, ctActor("req-1"))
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
			if _, err := s.Approve(ctx, list[0].SwitchID, list[0].RowVersion, ctActor("appr-"+string(rune('a'+i)))); err == nil {
				approved.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if approved.Load() != 1 {
		t.Fatalf("concurrent approve: %d succeeded", approved.Load())
	}
}

func TestPgContainment_RestoreNeedsEvidenceReviewReconciliationAndIndependentActors(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	sw := ctEngage(t, s, ctx, "le-1", containment.ClassPermitEvidenceVerification) // requester req-1, approver appr-1

	// nothing on record: unmet requirements, still contained
	_, err := s.Restore(ctx, sw.SwitchID, sw.RowVersion, "backlog-recon-9", ctActor("restorer-1"))
	ctWantCoded(t, err, containment.ErrRestoreRequirements)
	// the reviewer must not be an engager
	_, err = s.Review(ctx, sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", ctActor("appr-1"))
	ctWantCoded(t, err, containment.ErrNotIndependent)
	_, err = s.Review(ctx, sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", ctActor("req-1"))
	ctWantCoded(t, err, containment.ErrNotIndependent)
	// both references are required
	if _, err = s.Review(ctx, sw.SwitchID, sw.RowVersion, "", "rev-1", ctActor("reviewer-1")); err == nil {
		t.Fatal("review without evidence accepted")
	}
	rv, err := s.Review(ctx, sw.SwitchID, sw.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil || rv.ReviewedBy == nil || *rv.ReviewedBy != "reviewer-1" || rv.RowVersion != sw.RowVersion+1 {
		t.Fatalf("review: %v %+v", err, rv)
	}
	// reconciliation reference is required
	_, err = s.Restore(ctx, sw.SwitchID, rv.RowVersion, "  ", ctActor("restorer-1"))
	ctWantCoded(t, err, containment.ErrRestoreRequirements)
	// requester, approver and reviewer cannot restore
	for _, actor := range []string{"req-1", "appr-1", "reviewer-1"} {
		_, err = s.Restore(ctx, sw.SwitchID, rv.RowVersion, "backlog-recon-9", ctActor(actor))
		ctWantCoded(t, err, containment.ErrNotIndependent)
	}
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); !ctIsContained(err) {
		t.Fatalf("a refused restore lifted the switch: %v", err)
	}
	// the database refuses it as well
	if _, err := pool.Exec(context.Background(), `UPDATE legal_containment_switches SET status='RESTORED', reconciliation_ref='x', restored_by=requested_by, restored_at=now() WHERE switch_id=$1`, sw.SwitchID); err == nil {
		t.Fatal("database accepted restorer == requester")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE legal_containment_switches SET status='RESTORED', restored_by='restorer-1', restored_at=now() WHERE switch_id=$1`, sw.SwitchID); err == nil {
		t.Fatal("database accepted a restore with no reconciliation reference")
	}

	out, err := s.Restore(ctx, sw.SwitchID, rv.RowVersion, "backlog-recon-9", ctActor("restorer-1"))
	if err != nil || out.Status != containment.StatusRestored || out.RestoredBy == nil || *out.RestoredBy != "restorer-1" || out.ReconciliationRef == nil {
		t.Fatalf("restore: %v %+v", err, out)
	}
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); err != nil {
		t.Fatalf("restored switch still blocks: %v", err)
	}
	// terminal: it cannot be re-engaged or edited, and nothing is deleted
	if _, err := s.Approve(ctx, sw.SwitchID, out.RowVersion, ctActor("appr-2")); err == nil {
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
	ctPropose(t, s, ctx, "le-1", containment.ClassPermitEvidenceVerification)
}

func TestPgContainment_ExpiryNeverReleasesAnEngagedSwitch_AndAProposalCannotOutliveItsExpiry(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	sw := ctEngage(t, s, ctx, "le-1", containment.ClassPermitConflictResolution)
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
	if err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution); !ctIsContained(err) {
		t.Fatalf("an expired engaged switch released the command class: %v", err)
	}
	got, _ := s.Get(ctx, sw.SwitchID)
	if !got.OverdueReview || got.Status != containment.StatusEngaged {
		t.Fatalf("expected an overdue engaged switch, got %+v", got)
	}

	// a proposal past its expiry cannot be approved
	p := ctPropose(t, s, ctx, "le-2", containment.ClassPermitConflictResolution)
	for _, q := range []string{
		`ALTER TABLE legal_containment_switches DISABLE TRIGGER trg_legal_containment_switch_guard`,
		`UPDATE legal_containment_switches SET expires_at = now() - interval '1 minute' WHERE switch_id='` + p.SwitchID + `'`,
		`ALTER TABLE legal_containment_switches ENABLE TRIGGER trg_legal_containment_switch_guard`,
	} {
		if _, err := pool.Exec(context.Background(), q); err != nil {
			t.Fatal(q, err)
		}
	}
	_, err := s.Approve(ctx, p.SwitchID, p.RowVersion, ctActor("appr-1"))
	ctWantCoded(t, err, containment.ErrExpired)
	// validation: window, purpose, scope, class
	for name, req := range map[string]containment.ProposeRequest{
		"past":    {LegalEntityID: "le-3", CommandClass: containment.ClassPermitConflictResolution, Purpose: "a sufficient purpose", ExpiresAt: time.Now().Add(-time.Minute)},
		"far":     {LegalEntityID: "le-3", CommandClass: containment.ClassPermitConflictResolution, Purpose: "a sufficient purpose", ExpiresAt: time.Now().Add(31 * 24 * time.Hour)},
		"purpose": {LegalEntityID: "le-3", CommandClass: containment.ClassPermitConflictResolution, Purpose: "short", ExpiresAt: time.Now().Add(time.Hour)},
		"entity":  {LegalEntityID: " ", CommandClass: containment.ClassPermitConflictResolution, Purpose: "a sufficient purpose", ExpiresAt: time.Now().Add(time.Hour)},
		"class":   {LegalEntityID: "le-3", CommandClass: "NOPE", Purpose: "a sufficient purpose", ExpiresAt: time.Now().Add(time.Hour)},
	} {
		if _, err := s.Propose(ctx, req, ctActor("req-1")); err == nil {
			t.Fatalf("%s: invalid proposal accepted", name)
		}
	}
}

func TestPgContainment_CancelOnlyAProposal(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	p := ctPropose(t, s, ctx, "le-1", containment.ClassPermitConflictResolution)
	c, err := s.Cancel(ctx, p.SwitchID, p.RowVersion, ctActor("req-1"))
	if err != nil || c.Status != containment.StatusCancelled {
		t.Fatalf("cancel: %v", err)
	}
	e := ctEngage(t, s, ctx, "le-1", containment.ClassPermitConflictResolution)
	_, err = s.Cancel(ctx, e.SwitchID, e.RowVersion, ctActor("req-1"))
	ctWantCoded(t, err, containment.ErrInvalidState)
	if err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution); !ctIsContained(err) {
		t.Fatal("cancelling an engaged switch lifted it")
	}
}
