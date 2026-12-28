package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// Supervised reconciliation of quarantined cases (migration 000012). Quarantined rows exist only as migration 000010 makes
// them from pre-Q8 data, so these tests build the historical shapes (historicalDisputeData), apply 000010-000012 and then
// drive the real store. They need TEST_DATABASE_URL naming a throwaway database. The test database user is a superuser, so
// row level security is NOT proven by these tests.

const qTenant = "tenant-a"

// qenv is a database migrated through 000012 with two quarantined cases: d-resolved-wd (RESOLVED, outcome WITHDRAWN) and
// d-withdrawn-merits (WITHDRAWN, outcome UPHELD). alice raised every case.
func qenv(t *testing.T) (*migrationHarness, *store.PgStore) {
	t.Helper()
	m := newMigrationHarness(t)
	m.applyThrough("000009")
	historicalDisputeData(m)
	for _, p := range []string{"000010", "000011", "000012", "000014", "000015", "000016", "000017", "000018"} {
		if err := m.up(p); err != nil {
			t.Fatalf("%s up: %v", p, err)
		}
	}
	return m, store.NewPgStore(m.pool)
}

func asV(actor, subject string, version int64) context.Context {
	ctx := asSubject(qTenant, actor, subject)
	if version > 0 {
		ctx = store.WithExpectedDisputeVersion(ctx, version)
	}
	return ctx
}

func proposal(state domain.DisputeStatus, outcome domain.OutcomeCode) domain.ProposeQuarantineReconciliationRequest {
	r := domain.ProposeQuarantineReconciliationRequest{TargetState: state, OutcomeCode: outcome, Reason: "the signed record shows the true outcome",
		EvidenceRefs: []string{"v://record-1"}, PolicyVersion: "dp-2026.1", DecisionDate: "2026-12-01", EffectiveDate: "2026-12-15"}
	switch outcome {
	case domain.OutcomePartiallyUpheld:
		r.ScopeItems = []domain.ScopeItem{{Issue: "penalty", Reason: "delivered on time"}}
		r.RemedyCommandRefs = []string{"cmd://remedy/1"}
	case domain.OutcomeUpheld, domain.OutcomeSettled:
		r.RemedyCommandRefs = []string{"cmd://remedy/1"}
	}
	return r
}

func rowVersion(t *testing.T, m *migrationHarness, id string) int64 {
	t.Helper()
	var v int64
	if err := m.pool.QueryRow(context.Background(), `SELECT row_version FROM obligation_disputes WHERE dispute_id=$1`, id).Scan(&v); err != nil {
		t.Fatalf("row_version %s: %v", id, err)
	}
	return v
}

func scalar(t *testing.T, m *migrationHarness, sql string, args ...any) string {
	t.Helper()
	var s *string
	if err := m.pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	if s == nil {
		return ""
	}
	return *s
}

func mustPropose(t *testing.T, s *store.PgStore, m *migrationHarness, id string, req domain.ProposeQuarantineReconciliationRequest) *domain.QuarantineReconciliation {
	t.Helper()
	rec, err := s.ProposeQuarantineReconciliation(asV("carol", "carol", rowVersion(t, m, id)), id, req)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	return rec
}

func TestQuarantine_ListShowsOnlyQuarantinedCases(t *testing.T) {
	m, s := qenv(t)
	got, _, err := s.ListQuarantinedDisputes(asV("carol", "carol", 0), "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, q := range got {
		ids = append(ids, q.DisputeID)
		if q.ReconciliationStatus != "QUARANTINED" || q.QuarantineReason == "" || q.RowVersion != rowVersion(t, m, q.DisputeID) || len(q.Reconciliations) != 0 {
			t.Errorf("unexpected list row %+v", q)
		}
	}
	if len(got) != 2 || !(strings.Contains(strings.Join(ids, ","), "d-resolved-wd") && strings.Contains(strings.Join(ids, ","), "d-withdrawn-merits")) {
		t.Fatalf("listed %v, want exactly the two quarantined cases", ids)
	}
	if _, _, err := s.ListQuarantinedDisputes(asV("carol", "carol", 0), "free text", 0, 0); err == nil {
		t.Fatal("an unknown reconciliation_status filter was accepted")
	}
}

func TestQuarantine_ProposeThenApprove_FlipsOnlyTheFlag_EverythingElsePreserved(t *testing.T) {
	m, s := qenv(t)
	bg := context.Background()
	const id = "d-resolved-wd"
	// everything that must not move
	caseBefore := scalar(t, m, `SELECT (to_jsonb(d) - ARRAY['reconciliation_status','reconciliation_note','reconciled_by','reconciled_at','quarantine_reconciliation_id','updated_at','row_version'])::text FROM obligation_disputes d WHERE dispute_id=$1`, id)
	obBefore := scalar(t, m, `SELECT to_jsonb(o)::text FROM obligations o WHERE obligation_id='o-resolved-wd'`)
	quarBefore := scalar(t, m, `SELECT to_jsonb(q)::text FROM obligation_dispute_quarantine q WHERE dispute_id=$1`, id)
	var histBefore int
	_ = m.pool.QueryRow(bg, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1`, id).Scan(&histBefore)

	rec := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeSettled))
	if rec.Status != domain.ReconciliationProposed || rec.CaseStatusAtProposal != domain.DisputeResolved || rec.CaseOutcomeAtProposal == nil || *rec.CaseOutcomeAtProposal != domain.OutcomeWithdrawn {
		t.Fatalf("proposal %+v", rec)
	}
	if got := scalar(t, m, `SELECT reconciliation_status FROM obligation_disputes WHERE dispute_id=$1`, id); got != "QUARANTINED" {
		t.Fatalf("a proposal alone moved the case to %s", got)
	}
	v := rowVersion(t, m, id)
	done, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{Note: "agreed"})
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if done.Status != domain.ReconciliationApproved || done.DecidedBy == nil || *done.DecidedBy != "dave" || done.CaseRowVersion != v+1 {
		t.Fatalf("approved %+v (case row_version was %d)", done, v)
	}
	if got := scalar(t, m, `SELECT reconciliation_status FROM obligation_disputes WHERE dispute_id=$1`, id); got != "RECONCILED" {
		t.Fatalf("case is %s after approval", got)
	}
	if got := scalar(t, m, `SELECT quarantine_reconciliation_id FROM obligation_disputes WHERE dispute_id=$1`, id); got != rec.ReconciliationID {
		t.Fatalf("case points at %q", got)
	}
	// original facts: status/outcome and every decision field are as recorded; the quarantine copy and the obligation are untouched
	if got := scalar(t, m, `SELECT (to_jsonb(d) - ARRAY['reconciliation_status','reconciliation_note','reconciled_by','reconciled_at','quarantine_reconciliation_id','updated_at','row_version'])::text FROM obligation_disputes d WHERE dispute_id=$1`, id); got != caseBefore {
		t.Fatalf("the case row changed beyond the reconciliation columns:\n%s\n%s", caseBefore, got)
	}
	if got := scalar(t, m, `SELECT status||'/'||outcome_code FROM obligation_disputes WHERE dispute_id=$1`, id); got != "RESOLVED/WITHDRAWN" {
		t.Fatalf("the recorded state/outcome was rewritten: %s", got)
	}
	if got := scalar(t, m, `SELECT to_jsonb(q)::text FROM obligation_dispute_quarantine q WHERE dispute_id=$1`, id); got != quarBefore {
		t.Fatal("the quarantine copy changed")
	}
	if got := scalar(t, m, `SELECT to_jsonb(o)::text FROM obligations o WHERE obligation_id='o-resolved-wd'`); got != obBefore {
		t.Fatalf("the obligation changed (status, due date, breach facts or row_version):\n%s\n%s", obBefore, got)
	}
	// history is append-only: the earlier rows are intact and two were added (proposed, approved)
	var histAfter int
	_ = m.pool.QueryRow(bg, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1`, id).Scan(&histAfter)
	if histAfter != histBefore+2 {
		t.Fatalf("history %d -> %d, want +2", histBefore, histAfter)
	}
	if _, err := m.pool.Exec(bg, `UPDATE obligation_dispute_events SET note='x' WHERE dispute_id=$1`, id); err == nil {
		t.Fatal("history accepted an UPDATE")
	}
	// the detail shows the reconciliation; the list moves the case to RECONCILED
	d, err := s.GetDispute(asV("carol", "carol", 0), id)
	if err != nil || len(d.QuarantineReconciliations) != 1 || d.QuarantineReconciliations[0].Status != domain.ReconciliationApproved || d.ReconciliationStatus != "RECONCILED" {
		t.Fatalf("detail %+v, err %v", d.QuarantineReconciliations, err)
	}
	left, _, _ := s.ListQuarantinedDisputes(asV("carol", "carol", 0), "", 0, 0)
	if len(left) != 1 || left[0].DisputeID != "d-withdrawn-merits" {
		t.Fatalf("still quarantined: %+v", left)
	}
	// a reconciled case cannot be reconciled again
	if _, err := s.ProposeQuarantineReconciliation(asV("carol", "carol", rowVersion(t, m, id)), id, proposal(domain.DisputeResolved, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrDisputeNotQuarantined) {
		t.Fatalf("re-propose on a reconciled case = %v", err)
	}
	// events
	types := scalar(t, m, `SELECT string_agg(event_type, ',' ORDER BY created_at) FROM outbox_events WHERE aggregate_id='o-resolved-wd'`)
	if !strings.Contains(types, "obligation.dispute_quarantine_reconciliation_proposed,obligation.dispute_quarantine_reconciliation_approved") {
		t.Fatalf("events %q", types)
	}
}

func TestQuarantine_EveryTaxonomyMapping_AndWhatTheLawDoesNotAllow(t *testing.T) {
	m, s := qenv(t)
	for _, c := range []struct {
		id      string
		state   domain.DisputeStatus
		outcome domain.OutcomeCode
	}{
		{"d-resolved-wd", domain.DisputeResolved, domain.OutcomeUpheld},
		{"d-withdrawn-merits", domain.DisputeResolved, domain.OutcomeRejected},
	} {
		if rec, err := s.ProposeQuarantineReconciliation(asV("carol", "carol", rowVersion(t, m, c.id)), c.id, proposal(c.state, c.outcome)); err != nil || rec.OutcomeCode != c.outcome {
			t.Errorf("%s -> %s/%s: %v", c.id, c.state, c.outcome, err)
		}
	}
	// a WITHDRAWN mapping for the case recorded as RESOLVED/WITHDRAWN is also a legitimate reviewer choice
	m2, s2 := qenv(t)
	if _, err := s2.ProposeQuarantineReconciliation(asV("carol", "carol", rowVersion(t, m2, "d-resolved-wd")), "d-resolved-wd", proposal(domain.DisputeWithdrawn, domain.OutcomeWithdrawn)); err != nil {
		t.Errorf("WITHDRAWN/WITHDRAWN: %v", err)
	}
	// refused by the service
	for name, req := range map[string]domain.ProposeQuarantineReconciliationRequest{
		"RESOLVED with WITHDRAWN": proposal(domain.DisputeResolved, domain.OutcomeWithdrawn),
		"WITHDRAWN with a merits": proposal(domain.DisputeWithdrawn, domain.OutcomeUpheld),
		"free-text outcome":       proposal(domain.DisputeResolved, "kind of upheld"),
		"free-text state":         proposal("CLOSED", domain.OutcomeUpheld),
		"OPEN state":              proposal(domain.DisputeOpen, domain.OutcomeUpheld),
		"no remedy for UPHELD": func() domain.ProposeQuarantineReconciliationRequest {
			r := proposal(domain.DisputeResolved, domain.OutcomeUpheld)
			r.RemedyCommandRefs = nil
			return r
		}(),
		"no evidence": func() domain.ProposeQuarantineReconciliationRequest {
			r := proposal(domain.DisputeResolved, domain.OutcomeRejected)
			r.EvidenceRefs = nil
			return r
		}(),
	} {
		if _, err := s.ProposeQuarantineReconciliation(asV("carol", "carol", rowVersion(t, m, "d-resolved-wd")), "d-resolved-wd", req); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// the database refuses a mapping outside the taxonomy even when the service is bypassed
	_, err := m.pool.Exec(context.Background(), `INSERT INTO obligation_dispute_quarantine_reconciliations
		(reconciliation_id, tenant_id, dispute_id, obligation_id, legal_entity_id, case_status_at_proposal, case_outcome_at_proposal, case_row_version_at_proposal,
		 target_state, outcome_code, reason, evidence_refs, policy_version, decision_date, effective_date, proposed_by, proposed_subject)
		VALUES ('x1','tenant-a','d-withdrawn-merits','o-withdrawn-merits','le-us','WITHDRAWN','UPHELD',1,'WITHDRAWN','UPHELD','r','["v"]','p','2026-12-01','2026-12-01','carol','carol')`)
	if err == nil {
		t.Fatal("the database accepted WITHDRAWN with a merits outcome")
	}
}

func TestQuarantine_NonQuarantinedCasesAreRefused(t *testing.T) {
	m, s := qenv(t)
	for _, id := range []string{"d-resolved", "d-withdrawn", "d-raised", "d-review"} {
		_, err := s.ProposeQuarantineReconciliation(asV("carol", "carol", rowVersion(t, m, id)), id, proposal(domain.DisputeResolved, domain.OutcomeUpheld))
		if !errors.Is(err, domain.ErrDisputeNotQuarantined) {
			t.Errorf("%s: %v, want ErrDisputeNotQuarantined", id, err)
		}
	}
	if _, err := s.ProposeQuarantineReconciliation(asV("carol", "carol", 1), "nope", proposal(domain.DisputeResolved, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrDisputeNotFound) {
		t.Errorf("unknown case: %v", err)
	}
}

func TestQuarantine_MakerChecker_SameActorSubjectAndRaiserRefused_ServiceAndDatabase(t *testing.T) {
	m, s := qenv(t)
	const id = "d-resolved-wd"
	// the raiser (alice) may not propose
	if _, err := s.ProposeQuarantineReconciliation(asV("alice", "alice", rowVersion(t, m, id)), id, proposal(domain.DisputeResolved, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrQuarantineProposerNotIndependent) {
		t.Fatalf("raiser proposing = %v", err)
	}
	// ... nor through a delegate acting for her
	if _, err := s.ProposeQuarantineReconciliation(asV("proxy", "alice", rowVersion(t, m, id)), id, proposal(domain.DisputeResolved, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrQuarantineProposerNotIndependent) {
		t.Fatalf("delegate of the raiser proposing = %v", err)
	}
	rec := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeSettled))
	v := rowVersion(t, m, id)
	for name, c := range map[string]context.Context{
		"proposer":                   asV("carol", "carol", v),
		"proposer's delegate":        asV("proxy", "carol", v),
		"someone acting as proposer": asV("carol", "other", v),
		"raiser":                     asV("alice", "alice", v),
		"raiser's delegate":          asV("proxy", "alice", v),
	} {
		_, aerr := s.ApproveQuarantineReconciliation(c, id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{})
		_, rerr := s.RejectQuarantineReconciliation(c, id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{Note: "n"})
		if !errors.Is(aerr, domain.ErrQuarantineMakerChecker) || !errors.Is(rerr, domain.ErrQuarantineMakerChecker) {
			t.Errorf("%s: approve = %v, reject = %v, want ErrQuarantineMakerChecker", name, aerr, rerr)
		}
	}
	if got := scalar(t, m, `SELECT reconciliation_status FROM obligation_disputes WHERE dispute_id=$1`, id); got != "QUARANTINED" {
		t.Fatalf("a refused approval left the case %s", got)
	}
	// the database enforces it too: approving as the proposer, or as the raiser, straight in SQL
	bg := context.Background()
	for _, who := range [][2]string{{"carol", "carol"}, {"alice", "alice"}, {"x", "Carol"}} {
		if _, err := m.pool.Exec(bg, `UPDATE obligation_dispute_quarantine_reconciliations SET status='APPROVED', decided_by=$1, decided_subject=$2, decided_at=now()
			WHERE reconciliation_id=$3`, who[0], who[1], rec.ReconciliationID); err == nil {
			t.Errorf("the database let %v approve", who)
		}
	}
	if _, err := m.pool.Exec(bg, `INSERT INTO obligation_dispute_quarantine_reconciliations
		(reconciliation_id, tenant_id, dispute_id, obligation_id, legal_entity_id, case_status_at_proposal, case_outcome_at_proposal, case_row_version_at_proposal,
		 target_state, outcome_code, reason, evidence_refs, policy_version, decision_date, effective_date, proposed_by, proposed_subject)
		VALUES ('x2','tenant-a','d-withdrawn-merits','o-withdrawn-merits','le-us','WITHDRAWN','UPHELD',$1,'WITHDRAWN','WITHDRAWN','r','["v"]','p','2026-12-01','2026-12-01','alice','alice')`,
		rowVersion(t, m, "d-withdrawn-merits")); err == nil {
		t.Fatal("the database let the raiser propose")
	}
	// an independent approver succeeds
	if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); err != nil {
		t.Fatalf("independent approval: %v", err)
	}
}

func TestQuarantine_MandatoryAndStaleVersion(t *testing.T) {
	m, s := qenv(t)
	const id = "d-resolved-wd"
	v := rowVersion(t, m, id)
	if _, err := s.ProposeQuarantineReconciliation(asV("carol", "carol", 0), id, proposal(domain.DisputeResolved, domain.OutcomeUpheld)); !errors.Is(err, domain.ErrExpectedVersionRequired) {
		t.Fatalf("propose without a version = %v", err)
	}
	var vc domain.VersionConflict
	if _, err := s.ProposeQuarantineReconciliation(asV("carol", "carol", v+5), id, proposal(domain.DisputeResolved, domain.OutcomeUpheld)); !errors.As(err, &vc) || vc.Current != v {
		t.Fatalf("stale propose = %v, want VersionConflict{%d}", err, v)
	}
	rec := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeSettled))
	if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", 0), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); !errors.Is(err, domain.ErrExpectedVersionRequired) {
		t.Fatalf("approve without a version = %v", err)
	}
	if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", v+1), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); !errors.As(err, &vc) {
		t.Fatalf("stale approve = %v", err)
	}
	if got := scalar(t, m, `SELECT status FROM obligation_dispute_quarantine_reconciliations WHERE reconciliation_id=$1`, rec.ReconciliationID); got != "PROPOSED" {
		t.Fatalf("a refused approval left the proposal %s", got)
	}
	// once approved, the old version is stale for any further command
	if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveQuarantineReconciliation(asV("erin", "erin", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); !errors.As(err, &vc) || vc.Current != v+1 {
		t.Fatalf("replayed approval = %v, want VersionConflict{%d}", err, v+1)
	}
}

func TestQuarantine_ConcurrentApprovals_ExactlyOneWins(t *testing.T) {
	m, s := qenv(t)
	const id = "d-resolved-wd"
	rec := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeSettled))
	v := rowVersion(t, m, id)
	approvers := []string{"dave", "erin", "frank", "gina", "hal", "ivy"}
	var wg sync.WaitGroup
	results := make([]error, len(approvers))
	for i, who := range approvers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = s.ApproveQuarantineReconciliation(asV(who, who, v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{})
		}()
	}
	wg.Wait()
	wins := 0
	for _, err := range results {
		var vc domain.VersionConflict
		switch {
		case err == nil:
			wins++
		case errors.As(err, &vc), errors.Is(err, domain.ErrQuarantineReconciliationDecided), errors.Is(err, domain.ErrDisputeNotQuarantined):
		default:
			t.Errorf("unexpected loser error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d concurrent approvals succeeded, want exactly 1 (%v)", wins, results)
	}
	if n := scalar(t, m, `SELECT count(*) FROM obligation_dispute_events WHERE dispute_id=$1 AND note LIKE '%approved%'`, id); n != "1" {
		t.Fatalf("%s approval history rows", n)
	}
	if n := scalar(t, m, `SELECT count(*) FROM outbox_events WHERE event_type='obligation.dispute_quarantine_reconciliation_approved'`); n != "1" {
		t.Fatalf("%s approved events", n)
	}
	if got := rowVersion(t, m, id); got != v+1 {
		t.Fatalf("case row_version %d, want %d (moved exactly once)", got, v+1)
	}
}

func TestQuarantine_ConcurrentProposals_OnePendingPerCase(t *testing.T) {
	m, s := qenv(t)
	const id = "d-resolved-wd"
	v := rowVersion(t, m, id)
	var wg sync.WaitGroup
	results := make([]error, 5)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = s.ProposeQuarantineReconciliation(asV("carol", "carol", v), id, proposal(domain.DisputeResolved, domain.OutcomeSettled))
		}()
	}
	wg.Wait()
	wins := 0
	for _, err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, domain.ErrQuarantineReconciliationPending) {
			t.Errorf("unexpected loser error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d concurrent proposals succeeded, want 1", wins)
	}
}

func TestQuarantine_Reject_LeavesCaseQuarantined_AndAllowsANewProposal_HistoryKept(t *testing.T) {
	m, s := qenv(t)
	const id = "d-withdrawn-merits"
	first := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeUpheld))
	v := rowVersion(t, m, id)
	if _, err := s.RejectQuarantineReconciliation(asV("dave", "dave", v), id, first.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); err == nil {
		t.Fatal("a rejection without a note was accepted")
	}
	rej, err := s.RejectQuarantineReconciliation(asV("dave", "dave", v), id, first.ReconciliationID, domain.DecideQuarantineReconciliationRequest{Note: "evidence does not support UPHELD"})
	if err != nil || rej.Status != domain.ReconciliationRejected || rej.CaseRowVersion != v {
		t.Fatalf("reject = %+v, %v", rej, err)
	}
	if got := scalar(t, m, `SELECT reconciliation_status FROM obligation_disputes WHERE dispute_id=$1`, id); got != "QUARANTINED" {
		t.Fatalf("case is %s after a rejection", got)
	}
	if _, err := s.ApproveQuarantineReconciliation(asV("erin", "erin", v), id, first.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); !errors.Is(err, domain.ErrQuarantineReconciliationDecided) {
		t.Fatalf("approving a rejected proposal = %v", err)
	}
	second := mustPropose(t, s, m, id, proposal(domain.DisputeWithdrawn, domain.OutcomeWithdrawn))
	if _, err := s.ApproveQuarantineReconciliation(asV("erin", "erin", rowVersion(t, m, id)), id, second.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); err != nil {
		t.Fatal(err)
	}
	d, _ := s.GetDispute(asV("carol", "carol", 0), id)
	if len(d.QuarantineReconciliations) != 2 || d.QuarantineReconciliations[0].Status != domain.ReconciliationRejected || d.QuarantineReconciliations[1].Status != domain.ReconciliationApproved {
		t.Fatalf("history of proposals: %+v", d.QuarantineReconciliations)
	}
	if _, err := s.ApproveQuarantineReconciliation(asV("erin", "erin", rowVersion(t, m, id)), id, "no-such", domain.DecideQuarantineReconciliationRequest{}); err == nil {
		t.Fatal("an unknown reconciliation id was accepted")
	}
}

func TestQuarantine_DatabaseRefusesEveryOtherWrite(t *testing.T) {
	m, s := qenv(t)
	bg := context.Background()
	const id = "d-resolved-wd"
	rec := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeSettled))
	exec := func(sql string, args ...any) error { _, err := m.pool.Exec(bg, sql, args...); return err }
	for name, sql := range map[string]string{
		"flag a case RECONCILED without an approved reconciliation": `UPDATE obligation_disputes SET reconciliation_status='RECONCILED', quarantine_reconciliation_id='` + rec.ReconciliationID + `' WHERE dispute_id='d-resolved-wd'`,
		"flag RECONCILED with no reconciliation id":                 `UPDATE obligation_disputes SET reconciliation_status='RECONCILED' WHERE dispute_id='d-resolved-wd'`,
		"rewrite the outcome of a closed case":                      `UPDATE obligation_disputes SET outcome_code='UPHELD' WHERE dispute_id='d-resolved-wd'`,
		"rewrite the status of a closed case":                       `UPDATE obligation_disputes SET status='WITHDRAWN' WHERE dispute_id='d-resolved-wd'`,
		"delete a case":                                             `DELETE FROM obligation_disputes WHERE dispute_id='d-resolved-wd'`,
		"edit the quarantine copy":                                  `UPDATE obligation_dispute_quarantine SET reason='x' WHERE dispute_id='d-resolved-wd'`,
		"delete the quarantine copy":                                `DELETE FROM obligation_dispute_quarantine WHERE dispute_id='d-resolved-wd'`,
		"edit a proposal's facts":                                   `UPDATE obligation_dispute_quarantine_reconciliations SET outcome_code='UPHELD', target_state='RESOLVED' WHERE reconciliation_id='` + rec.ReconciliationID + `'`,
		"delete a proposal":                                         `DELETE FROM obligation_dispute_quarantine_reconciliations WHERE reconciliation_id='` + rec.ReconciliationID + `'`,
		"set an approval without a decider":                         `UPDATE obligation_dispute_quarantine_reconciliations SET status='APPROVED' WHERE reconciliation_id='` + rec.ReconciliationID + `'`,
		"set a case's reconciliation id on an open case":            `UPDATE obligation_disputes SET quarantine_reconciliation_id='x' WHERE dispute_id='d-raised'`,
	} {
		if err := exec(sql); err == nil {
			t.Errorf("the database allowed: %s", name)
		}
	}
	// an approval written straight to the table by an independent decider is accepted for the proposal, but then a decided
	// proposal is immutable
	if err := exec(`UPDATE obligation_dispute_quarantine_reconciliations SET status='APPROVED', decided_by='dave', decided_subject='dave', decided_at=now() WHERE reconciliation_id=$1`, rec.ReconciliationID); err != nil {
		t.Fatalf("independent decision rejected: %v", err)
	}
	if err := exec(`UPDATE obligation_dispute_quarantine_reconciliations SET status='REJECTED', decision_note='n' WHERE reconciliation_id=$1`, rec.ReconciliationID); err == nil {
		t.Error("a decided proposal changed again")
	}
	// the case flag may now move, but nothing else about the case with it
	if err := exec(`UPDATE obligation_disputes SET reconciliation_status='RECONCILED', quarantine_reconciliation_id=$1, outcome_code='UPHELD' WHERE dispute_id='d-resolved-wd'`, rec.ReconciliationID); err == nil {
		t.Error("the flag flip carried an outcome rewrite")
	}
	if err := exec(`UPDATE obligation_disputes SET reconciliation_status='RECONCILED', quarantine_reconciliation_id=$1 WHERE dispute_id='d-resolved-wd'`, rec.ReconciliationID); err != nil {
		t.Errorf("the flag flip with an approved reconciliation was refused: %v", err)
	}
	if err := exec(`UPDATE obligation_disputes SET reconciliation_status='QUARANTINED', quarantine_reconciliation_id=NULL WHERE dispute_id='d-resolved-wd'`); err == nil {
		t.Error("a RECONCILED case went back to QUARANTINED")
	}
}

func TestQuarantine_Migration000012_DownRefusedWhileReconciliationsExist_ElseRoundTrips(t *testing.T) {
	m, s := qenv(t)
	bg := context.Background()
	// no reconciliation rows: down succeeds, and up again restores it
	if err := m.downMigration("000012"); err != nil {
		t.Fatalf("down with no reconciliation rows: %v", err)
	}
	if got := scalar(t, m, `SELECT to_regclass('obligation_dispute_quarantine_reconciliations')::text`); got != "" {
		t.Fatalf("down left the table behind: %s", got)
	}
	if err := m.up("000012"); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	rec := mustPropose(t, s, m, "d-resolved-wd", proposal(domain.DisputeResolved, domain.OutcomeSettled))
	err := m.downMigration("000012")
	if err == nil || !strings.Contains(err.Error(), "000012 down refused") {
		t.Fatalf("down with a reconciliation row = %v, want a refusal", err)
	}
	var n int
	_ = m.pool.QueryRow(bg, `SELECT count(*) FROM obligation_dispute_quarantine_reconciliations WHERE reconciliation_id=$1`, rec.ReconciliationID).Scan(&n)
	if n != 1 {
		t.Fatal("a refused down migration lost the reconciliation record")
	}
	// after an approval the case carries the reconciliation id: still refused
	if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", rowVersion(t, m, "d-resolved-wd")), "d-resolved-wd", rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := m.downMigration("000012"); err == nil {
		t.Fatal("down accepted after an approved reconciliation")
	}
}

// --- Q8 gap closure: pagination, original-decider independence, successor decisions ---

func TestQuarantine_ListIsPaged_TotalIsTheFilterNotThePage(t *testing.T) {
	_, s := qenv(t)
	ctx := asV("carol", "carol", 0)
	all, total, err := s.ListQuarantinedDisputes(ctx, "", 0, 0) // default limit
	if err != nil || total != 2 || len(all) != 2 {
		t.Fatalf("default page = %d rows, total %d, %v", len(all), total, err)
	}
	p1, total, err := s.ListQuarantinedDisputes(ctx, "", 1, 0)
	if err != nil || total != 2 || len(p1) != 1 || p1[0].DisputeID != all[0].DisputeID {
		t.Fatalf("page 1 = %+v total %d, %v", p1, total, err)
	}
	p2, total, err := s.ListQuarantinedDisputes(ctx, "", 1, 1)
	if err != nil || total != 2 || len(p2) != 1 || p2[0].DisputeID != all[1].DisputeID {
		t.Fatalf("page 2 = %+v total %d, %v", p2, total, err)
	}
	p3, total, err := s.ListQuarantinedDisputes(ctx, "", 1, 2)
	if err != nil || total != 2 || len(p3) != 0 {
		t.Fatalf("past the end = %+v total %d, %v", p3, total, err)
	}
	if big, _, err := s.ListQuarantinedDisputes(ctx, "", 100000, 0); err != nil || len(big) != 2 {
		t.Fatalf("an over-max limit must clamp, not fail: %d rows, %v", len(big), err)
	}
	if rec, total, err := s.ListQuarantinedDisputes(ctx, "RECONCILED", 10, 0); err != nil || total != 0 || len(rec) != 0 {
		t.Fatalf("RECONCILED filter = %d rows total %d, %v", len(rec), total, err)
	}
}

func TestQuarantine_ApproverIndependentOfTheOriginalDecider_ServiceAndDatabase(t *testing.T) {
	m, s := qenv(t)
	const id = "d-resolved-wd" // decided by bob (resolved_by and resolved_subject), raised by alice
	rec := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeSettled))
	v := rowVersion(t, m, id)
	for name, c := range map[string]context.Context{
		"original decider":             asV("bob", "bob", v),
		"original decider (case)":      asV("BOB", "bob", v),
		"delegate of the decider":      asV("proxy", "bob", v),
		"someone acting as the decider": asV("bob", "other", v),
	} {
		_, aerr := s.ApproveQuarantineReconciliation(c, id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{})
		_, rerr := s.RejectQuarantineReconciliation(c, id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{Note: "n"})
		if !errors.Is(aerr, domain.ErrQuarantineOriginalDecider) || !errors.Is(rerr, domain.ErrQuarantineOriginalDecider) {
			t.Errorf("%s: approve = %v, reject = %v, want ErrQuarantineOriginalDecider", name, aerr, rerr)
		}
	}
	if got := scalar(t, m, `SELECT reconciliation_status FROM obligation_disputes WHERE dispute_id=$1`, id); got != "QUARANTINED" {
		t.Fatalf("a refused approval left the case %s", got)
	}
	// the database refuses it too when the service is bypassed
	for _, who := range [][2]string{{"bob", "bob"}, {"x", "Bob"}, {"BOB", "x"}} {
		if _, err := m.pool.Exec(context.Background(), `UPDATE obligation_dispute_quarantine_reconciliations SET status='APPROVED', decided_by=$1, decided_subject=$2, decided_at=now() WHERE reconciliation_id=$3`,
			who[0], who[1], rec.ReconciliationID); err == nil {
			t.Errorf("the database let the original decider %v approve", who)
		}
	}
	// an independent principal still can
	if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); err != nil {
		t.Fatalf("independent approval: %v", err)
	}
}

func TestQuarantine_Approval_AccountsForASuccessorDecision_ServiceAndDatabase(t *testing.T) {
	m, s := qenv(t)
	const id = "d-resolved-wd"
	bg := context.Background()
	// erin records a successor decision (UPHELD) on the quarantined case
	zero := 0
	if _, err := s.RecordSuccessorDecision(asV("erin", "erin", 0), id, successorReq(&zero, domain.OutcomeUpheld)); err != nil {
		t.Fatalf("successor: %v", err)
	}
	// a proposal that ignores it (SETTLED), and one that withdraws, are refused at approval and stay PROPOSED
	for _, c := range []struct {
		state   domain.DisputeStatus
		outcome domain.OutcomeCode
	}{{domain.DisputeResolved, domain.OutcomeSettled}, {domain.DisputeWithdrawn, domain.OutcomeWithdrawn}} {
		rec := mustPropose(t, s, m, id, proposal(c.state, c.outcome))
		v := rowVersion(t, m, id)
		if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); !errors.Is(err, domain.ErrQuarantineSuccessorConflict) {
			t.Fatalf("%s/%s approval = %v, want ErrQuarantineSuccessorConflict", c.state, c.outcome, err)
		}
		if got := scalar(t, m, `SELECT status FROM obligation_dispute_quarantine_reconciliations WHERE reconciliation_id=$1`, rec.ReconciliationID); got != "PROPOSED" {
			t.Fatalf("a refused approval left the proposal %s", got)
		}
		if got := scalar(t, m, `SELECT reconciliation_status FROM obligation_disputes WHERE dispute_id=$1`, id); got != "QUARANTINED" {
			t.Fatalf("a refused approval left the case %s", got)
		}
		// the database backstop refuses it as well
		if _, err := m.pool.Exec(bg, `UPDATE obligation_dispute_quarantine_reconciliations SET status='APPROVED', decided_by='dave', decided_subject='dave', decided_at=now() WHERE reconciliation_id=$1`, rec.ReconciliationID); err == nil {
			t.Fatal("the database approved a reconciliation that contradicts the successor decision")
		}
		// the checker may still reject it, which frees the case for another proposal
		if _, err := s.RejectQuarantineReconciliation(asV("dave", "dave", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{Note: "ignores the successor"}); err != nil {
			t.Fatalf("reject: %v", err)
		}
	}
	// the successor's adjudicator is not independent of the case either
	rec := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeUpheld))
	v := rowVersion(t, m, id)
	if _, err := s.ApproveQuarantineReconciliation(asV("erin", "erin", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); !errors.Is(err, domain.ErrQuarantineOriginalDecider) {
		t.Fatalf("successor adjudicator approving = %v", err)
	}
	// a mapping that agrees with the latest successor (RESOLVED/UPHELD) is approved, and the successor row is untouched
	succBefore := scalar(t, m, `SELECT to_jsonb(s)::text FROM obligation_dispute_successors s WHERE dispute_id=$1`, id)
	if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", v), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); err != nil {
		t.Fatalf("agreeing approval: %v", err)
	}
	if got := scalar(t, m, `SELECT reconciliation_status FROM obligation_disputes WHERE dispute_id=$1`, id); got != "RECONCILED" {
		t.Fatalf("case is %s", got)
	}
	if got := scalar(t, m, `SELECT to_jsonb(s)::text FROM obligation_dispute_successors s WHERE dispute_id=$1`, id); got != succBefore {
		t.Fatal("the successor decision changed")
	}
}

func TestQuarantine_Approval_NoSuccessor_IsUnaffected(t *testing.T) {
	m, s := qenv(t)
	const id = "d-resolved-wd"
	rec := mustPropose(t, s, m, id, proposal(domain.DisputeWithdrawn, domain.OutcomeWithdrawn))
	if _, err := s.ApproveQuarantineReconciliation(asV("dave", "dave", rowVersion(t, m, id)), id, rec.ReconciliationID, domain.DecideQuarantineReconciliationRequest{}); err != nil {
		t.Fatalf("approval without a successor: %v", err)
	}
}

func TestQuarantine_Migration000014_DownRestoresTheGuard(t *testing.T) {
	m, s := qenv(t)
	if err := m.downMigration("000014"); err != nil {
		t.Fatalf("000014 down: %v", err)
	}
	// with 000012's guard only, the original decider is not refused by the database
	const id = "d-resolved-wd"
	rec := mustPropose(t, s, m, id, proposal(domain.DisputeResolved, domain.OutcomeSettled))
	if _, err := m.pool.Exec(context.Background(), `UPDATE obligation_dispute_quarantine_reconciliations SET status='APPROVED', decided_by='bob', decided_subject='bob', decided_at=now() WHERE reconciliation_id=$1`, rec.ReconciliationID); err != nil {
		t.Fatalf("after down the 000012 guard should allow it: %v", err)
	}
	if err := m.up("000014"); err != nil {
		t.Fatalf("000014 up again: %v", err)
	}
}
