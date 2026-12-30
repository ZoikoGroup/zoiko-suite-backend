package store_test

// PC-01 (ACC-15 negative path "posting races close transition", ACC-04 "closed period race during commit"): GL's period
// checks are remote reads made before the posting transaction, so the fence is the kernel seal. Every ledger writer takes the
// period's advisory lock shared inside its own transaction and reads the seal under it; a seal takes the lock exclusively.
//
// TestNoPostingSlipsIntoAPeriodAfterItsWatermark covers the kernel posting path with a burst. This pins the manual journal
// post and the reversal deterministically: a seal is held in progress (the lock taken exclusively and the SEALED row written,
// as ApplySeal does, but not committed), both requests are started, and the test waits until both are blocked on the lock
// before it lets the seal finish. Committed, the seal refuses both; rolled back, both post: they were waiting on the seal and
// nothing else.

import (
	"context"
	"testing"
	"time"
)

func TestPC01_AnInFlightJournalPostAndReversalWaitForTheSeal(t *testing.T) {
	for _, commit := range []bool{true, false} {
		name := map[bool]string{true: "the seal commits", false: "the seal rolls back"}[commit]
		t.Run(name, func(t *testing.T) {
			w := w2Setup(t)
			ctx := context.Background()
			first := w.post(t, "AR.INVOICE_ISSUED", "CUST-1", inv("120.00", "100.00", "20.00"))
			manual := map[string]any{"tenant_id": w.tenant, "legal_entity_id": w.entity, "fiscal_period": "2026-03", "description": "in flight",
				"correlation_id": "in-flight-1", "journal_type": "STANDARD", "transaction_date": "2026-03-10", "posting_date": "2026-03-10", "currency_code": "GBP",
				"lines": []any{map[string]any{"account_code": "6000", "debit_amount": 5}, map[string]any{"account_code": "2200", "credit_amount": 5}}}
			st, j := w.call("POST", "/v1/journals", w.tenant, "preparer", manual)
			if st != 201 {
				t.Fatalf("%d %v", st, j)
			}
			jid := j["journal_id"].(string)
			if st, _ := w.call("POST", "/v1/journals/"+jid+"/validate", w.tenant, "preparer", map[string]any{}); st != 200 {
				t.Fatal("validate")
			}

			// the seal in progress: what ApplySeal does, held open
			seal, err := w.admin.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer seal.Rollback(ctx) //nolint:errcheck
			if _, err := seal.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "period:"+w.tenant+":"+w.entity+":2026-03"); err != nil {
				t.Fatal(err)
			}
			if _, err := seal.Exec(ctx, `INSERT INTO period_seals (tenant_id, legal_entity_id, fiscal_period, status, watermark, sealed_by, sealed_at)
				SELECT $1::uuid, $2::uuid, '2026-03', 'SEALED', COALESCE(max(entry_seq), 0), 'close-svc', now() FROM ledger_entries WHERE tenant_id = $1::uuid`,
				w.tenant, w.entity); err != nil {
				t.Fatal(err)
			}

			type answer struct {
				st int
				b  map[string]any
			}
			posted, reversed := make(chan answer, 1), make(chan answer, 1)
			go func() {
				st, b := w.call("POST", "/v1/journals/"+jid+"/post", w.tenant, "preparer", map[string]any{})
				posted <- answer{st, b}
			}()
			go func() {
				st, b := w.call("POST", "/v1/journals/"+first["journal_id"].(string)+"/reverse", w.tenant, "reviewer",
					map[string]any{"reason": "x", "correlation_id": "rv-in-flight", "posting_date": "2026-03-20"})
				reversed <- answer{st, b}
			}()
			for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				var waiting int
				if err := w.admin.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting >= 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the post and the reversal never waited on the seal (%d waiting)", waiting)
				}
			}
			if commit {
				err = seal.Commit(ctx)
			} else {
				err = seal.Rollback(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			p, r := <-posted, <-reversed

			entries := w.count(t, `SELECT count(*) FROM ledger_entries WHERE journal_id = $1::uuid`, jid)
			reversals := w.count(t, `SELECT count(*) FROM journal_headers WHERE correlation_id = 'rv-in-flight'`)
			if commit {
				if p.st != 412 || p.b["error"] != "period_locked" || r.st != 412 {
					t.Fatalf("both see the seal that landed while they waited: post %d %v, reverse %d %v", p.st, p.b, r.st, r.b)
				}
				if entries != 0 || reversals != 0 || w.scalar(t, `SELECT status FROM journal_headers WHERE journal_id = $1::uuid`, jid) != "VALIDATED" {
					t.Fatal("nothing reached the ledger, and the journal is left unposted")
				}
				return
			}
			if p.st != 200 || r.st != 201 || entries == 0 || reversals != 1 {
				t.Fatalf("with no seal both post: post %d %v, reverse %d %v", p.st, p.b, r.st, r.b)
			}
		})
	}
}
