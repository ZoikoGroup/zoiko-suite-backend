//go:build integration

package store_test

// Tracker TR-05d4c (CTO directive ZS-FIN-CTO-003 Q12; migration 000036): a correction attempt's event says how it
// reached general-ledger-svc and intercompany-accounting-svc (correction_identity), and a return can wait on treasury's
// workload identity with a reason of its own. The events are checked against their schemas when the suite ends
// (contracttest.FinishSuite).

import (
	"context"
	"os"
	"strings"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

func tr05d4cEventData(t *testing.T, returnID, fact string) []map[string]string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `
		SELECT COALESCE(p->'data'->>'correction_identity', '<absent>'), COALESCE(p->'data'->>'correction_pending_reason', ''),
		       COALESCE(p->'data'->>'correction_attempted_by', '')
		  FROM (SELECT convert_from(payload, 'UTF8')::jsonb p, created_at FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = $2) e
		 ORDER BY created_at`, returnID, "com.zoikosuite.treasury.transfer-return."+fact)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]string
	for rows.Next() {
		var identity, reason, by string
		if err := rows.Scan(&identity, &reason, &by); err != nil {
			t.Fatal(err)
		}
		out = append(out, map[string]string{"identity": identity, "reason": reason, "by": by})
	}
	return out
}

func TestTR05d4c_EachAttemptsEventSaysHowItWent(t *testing.T) {
	x, tr, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	outcome := func(reason, identity, journal string) *domain.TransferReturn {
		t.Helper()
		got, err := testStore.RecordReturnCorrectionOutcome(x.ctx, domain.ReturnCorrectionOutcome{TenantID: x.tenantID, TransferID: tr.TransferID,
			ReturnID: r.ReturnID, ActorPrincipalID: "controller-1", CorrectionJournalID: journal, PendingReason: reason,
			PendingDetail: map[bool]string{true: "", false: "because " + reason}[reason == ""], CorrectionIdentity: identity,
			IntercompanyCorrectionID: map[bool]string{true: "ic-1", false: ""}[reason == ""]})
		if err != nil {
			t.Fatalf("%s/%s: %v", reason, identity, err)
		}
		return got
	}
	// Not enrolled, then identity-context down, then a blocker before any call, then reconciled as the workload.
	if got := outcome(domain.PendingWorkloadIdentityRefused, domain.CorrectionIdentityWorkload, ""); got.Status != domain.ReturnCorrectionPending ||
		got.CorrectionPendingReason != domain.PendingWorkloadIdentityRefused {
		t.Fatalf("refused: %+v", got)
	}
	outcome(domain.PendingWorkloadIdentityUnavailable, domain.CorrectionIdentityWorkload, "")
	outcome(domain.PendingGLUnavailable, "", "")
	if got := outcome("", domain.CorrectionIdentityWorkload, "j-corr"); got.Status != domain.ReturnReconciled {
		t.Fatalf("reconciled: %+v", got)
	}
	blocked := tr05d4cEventData(t, r.ReturnID, "correction-blocked")
	if len(blocked) != 3 ||
		blocked[0]["identity"] != "WORKLOAD" || blocked[0]["reason"] != "WORKLOAD_IDENTITY_REFUSED" || blocked[0]["by"] != "controller-1" ||
		blocked[1]["identity"] != "WORKLOAD" || blocked[1]["reason"] != "WORKLOAD_IDENTITY_UNAVAILABLE" ||
		blocked[2]["identity"] != "<absent>" || blocked[2]["reason"] != "GL_UNAVAILABLE" {
		t.Fatalf("blocked events %v", blocked)
	}
	if rec := tr05d4cEventData(t, r.ReturnID, "reconciled"); len(rec) != 1 || rec[0]["identity"] != "WORKLOAD" || rec[0]["by"] != "controller-1" {
		t.Fatalf("reconciled events %v", rec)
	}

	// The interim way is said as plainly.
	x2, tr2, r2 := tr05d3Verified(t, true, "39", "1", "PAYER")
	if _, err := testStore.RecordReturnCorrectionOutcome(x2.ctx, domain.ReturnCorrectionOutcome{TenantID: x2.tenantID, TransferID: tr2.TransferID,
		ReturnID: r2.ReturnID, ActorPrincipalID: "controller-2", CorrectionJournalID: "j-2", IntercompanyCorrectionID: "ic-2",
		CorrectionIdentity: domain.CorrectionIdentityForwarded}); err != nil {
		t.Fatal(err)
	}
	if rec := tr05d4cEventData(t, r2.ReturnID, "reconciled"); len(rec) != 1 || rec[0]["identity"] != "FORWARDED" {
		t.Fatalf("forwarded events %v", rec)
	}
}

func TestTR05d4c_TheDatabaseKnowsTheNewReasonsOnly(t *testing.T) {
	_, _, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	bg := context.Background()
	attempt := `correction_attempts = correction_attempts + 1, correction_attempted_by = 'c', correction_attempted_at = now()`
	for reason, ok := range map[string]bool{
		"WORKLOAD_IDENTITY_REFUSED":     true,
		"WORKLOAD_IDENTITY_UNAVAILABLE": true,
		"WORKLOAD_IDENTITY_FORWARDED":   false,
		"workload_identity_refused":     false,
	} {
		tx, err := testPool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(bg, `UPDATE treasury_transfer_returns SET status = 'CORRECTION_PENDING', correction_pending_reason = '`+reason+`', `+
			attempt+` WHERE return_id = $1`, r.ReturnID)
		_ = tx.Rollback(bg)
		if ok && err != nil {
			t.Errorf("%s refused: %v", reason, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "transfer_return_correction_pending")) {
			t.Errorf("%s: %v", reason, err)
		}
	}
}

// 000036 down is refused while a return waits on the workload identity, also when run as the table's owner (FORCE row
// security would otherwise hide every row from it); without one it restores 000035's list and applies again.
func TestTR05d4c_MigrationDownAndUp(t *testing.T) {
	x, tr, r := tr05d3Verified(t, true, "39", "1", "PAYER")
	if _, err := testStore.RecordReturnCorrectionOutcome(x.ctx, domain.ReturnCorrectionOutcome{TenantID: x.tenantID, TransferID: tr.TransferID,
		ReturnID: r.ReturnID, ActorPrincipalID: "c", PendingReason: domain.PendingWorkloadIdentityRefused, PendingDetail: "not enrolled",
		CorrectionIdentity: domain.CorrectionIdentityWorkload}); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000036_return_correction_workload_reasons.down.sql"), read("000036_return_correction_workload_reasons.up.sql")
	bg := context.Background()
	if _, err := testPool.Exec(bg, `DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'tr05d4c_owner') THEN
		CREATE ROLE tr05d4c_owner NOSUPERUSER NOBYPASSRLS; END IF; END $$`); err != nil {
		t.Fatal(err)
	}
	// run executes stmts in one transaction, always rolled back; it returns the first error.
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
	asOwner := []string{`ALTER TABLE treasury_transfer_returns OWNER TO tr05d4c_owner`, `SET LOCAL ROLE tr05d4c_owner`}
	if err := run(append(asOwner, down)...); err == nil || !strings.Contains(err.Error(), "000036 down refused") ||
		!strings.Contains(err.Error(), "pending on treasury's workload identity") {
		t.Fatalf("down as the owner: %v", err)
	}
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000036 down refused") {
		t.Fatalf("down as the superuser: %v", err)
	}
	clear := `SET LOCAL session_replication_role = replica`
	other := `UPDATE treasury_transfer_returns SET correction_pending_reason = 'GL_REFUSED' WHERE correction_pending_reason LIKE 'WORKLOAD_IDENTITY_%'`
	back := `SET LOCAL session_replication_role = origin`
	forced := `DO $$ BEGIN IF NOT (SELECT relforcerowsecurity FROM pg_class WHERE relname = 'treasury_transfer_returns') THEN
		RAISE EXCEPTION 'row security not forced after 000036 down'; END IF; END $$`
	pending := `UPDATE treasury_transfer_returns SET correction_pending_reason = 'WORKLOAD_IDENTITY_UNAVAILABLE' WHERE return_id = '` + r.ReturnID + `'`
	// Without one waiting: down succeeds as the owner, keeps row security forced, and restores 000035's list.
	if err := run(append([]string{clear, other, back}, append(asOwner, down, forced)...)...); err != nil {
		t.Fatalf("down without a workload wait: %v", err)
	}
	if err := run(clear, other, back, down, clear, pending); err == nil || !strings.Contains(err.Error(), "transfer_return_correction_pending") {
		t.Fatalf("000035's list after down: %v", err)
	}
	if err := run(clear, other, back, down, up, clear, pending); err != nil {
		t.Fatalf("down and up: %v", err)
	}
}
