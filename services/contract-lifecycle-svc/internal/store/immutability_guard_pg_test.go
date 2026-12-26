package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// LEG-CTRL-002 / LEG-CTRL-011 at the database: an approved or executed instrument cannot be edited in place by any
// path, only through the permitted transitions (amend, renew, terminate, novate, invalidate approval).
func TestContractImmutability_DatabaseGuard(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := context.Background()
	c := newContract("le-gb", "drafter-1")
	if err := s.CreateContract(tenantCtx("tenant-a"), c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	id := c.ContractID
	run := func(q string) error { _, err := pool.Exec(ctx, q, id); return err }
	mustOK := func(q string) {
		t.Helper()
		if err := run(q); err != nil {
			t.Fatalf("should be allowed: %s: %v", q, err)
		}
	}
	mustFail := func(q, why string) {
		t.Helper()
		err := run(q)
		if err == nil {
			t.Fatalf("database accepted: %s", q)
		}
		if why != "" && !strings.Contains(err.Error(), why) {
			t.Fatalf("%s: wrong refusal: %v", q, err)
		}
	}

	// A draft is freely editable.
	mustOK(`UPDATE contracts SET title='Draft edit', total_value=1 WHERE contract_id=$1`)

	// APPROVED: nothing in the terms moves.
	mustOK(`UPDATE contracts SET status='APPROVED', approved_document_hash='aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' WHERE contract_id=$1`)
	mustFail(`UPDATE contracts SET title='sneaky' WHERE contract_id=$1`, "amendment")
	mustFail(`UPDATE contracts SET total_value=999 WHERE contract_id=$1`, "amendment")
	mustFail(`UPDATE contracts SET total_value=999, amended_at=now() WHERE contract_id=$1`, "amendment") // amend needs EFFECTIVE
	mustFail(`UPDATE contracts SET counterparty_id='cp-evil', counterparty_name='Evil' WHERE contract_id=$1`, "novation")
	mustFail(`UPDATE contracts SET currency='EUR' WHERE contract_id=$1`, "immutable")
	mustFail(`UPDATE contracts SET approved_document_hash='cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc' WHERE contract_id=$1`, "sealed")
	mustFail(`DELETE FROM contracts WHERE contract_id=$1`, "never deleted")
	// Invalidating the approval (APPROVED -> DRAFT) is the permitted way back, and clears the sealed digest.
	mustOK(`UPDATE contracts SET status='DRAFT', approved_document_hash=NULL WHERE contract_id=$1`)
	mustOK(`UPDATE contracts SET title='Edited after invalidation' WHERE contract_id=$1`)

	// EXECUTED / EFFECTIVE.
	mustOK(`UPDATE contracts SET status='APPROVED', approved_document_hash='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' WHERE contract_id=$1`)
	mustOK(`UPDATE contracts SET status='EXECUTED', executed_at=now(), signed_by='sig', document_hash='dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd', document_vault_id='v1' WHERE contract_id=$1`)
	mustFail(`UPDATE contracts SET title='x' WHERE contract_id=$1`, "amendment")
	mustFail(`UPDATE contracts SET document_hash='eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee' WHERE contract_id=$1`, "execution evidence")
	mustFail(`UPDATE contracts SET signed_by='someone-else' WHERE contract_id=$1`, "execution evidence")
	mustFail(`UPDATE contracts SET executed_at=now() - interval '1 day' WHERE contract_id=$1`, "execution evidence")
	mustFail(`UPDATE contracts SET status='DRAFT' WHERE contract_id=$1`, "illegal status")
	mustFail(`UPDATE contracts SET status='APPROVED' WHERE contract_id=$1`, "illegal status")
	mustOK(`UPDATE contracts SET status='EFFECTIVE', effective_at=now() WHERE contract_id=$1`)
	mustFail(`UPDATE contracts SET status='REVIEW' WHERE contract_id=$1`, "illegal status")
	mustFail(`UPDATE contracts SET title='x' WHERE contract_id=$1`, "amendment")
	mustFail(`UPDATE contracts SET effective_to='2031-01-01' WHERE contract_id=$1`, "renewal or termination")
	mustFail(`UPDATE contracts SET effective_from='2020-01-01' WHERE contract_id=$1`, "immutable")
	mustFail(`UPDATE contracts SET legal_entity_id='le-other' WHERE contract_id=$1`, "identity")
	mustFail(`UPDATE contracts SET contract_type='EMPLOYMENT' WHERE contract_id=$1`, "identity")
	mustFail(`DELETE FROM contracts WHERE contract_id=$1`, "never deleted")

	// The permitted transitions still work.
	mustOK(`UPDATE contracts SET title='Amended', total_value=70000, amended_at=now(), amended_by='u' WHERE contract_id=$1`)
	mustOK(`UPDATE contracts SET effective_to='2031-01-01', renewed_at=now(), renewed_by='u' WHERE contract_id=$1`)
	mustOK(`UPDATE contracts SET counterparty_id='cp-002', counterparty_name='Newco' WHERE contract_id=$1`)
	mustOK(`UPDATE contracts SET status='TERMINATED', terminated_at=now(), effective_to='2030-01-01' WHERE contract_id=$1`)
	mustFail(`UPDATE contracts SET title='after end' WHERE contract_id=$1`, "amendment")
	mustOK(`UPDATE contracts SET status='ARCHIVED' WHERE contract_id=$1`)
}

func TestContractVersions_AppendOnlyAtDatabase(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := context.Background()
	c := newContract("le-gb", "drafter-1")
	if err := s.CreateContract(tenantCtx("tenant-a"), c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	vs, err := s.ListContractVersions(tenantCtx("tenant-a"), c.ContractID)
	if err != nil || len(vs) == 0 {
		t.Fatalf("versions: %v %d", err, len(vs))
	}
	for _, q := range []string{
		`UPDATE contract_versions SET title='rewritten' WHERE contract_id=$1`,
		`UPDATE contract_versions SET total_value=1 WHERE contract_id=$1`,
		`DELETE FROM contract_versions WHERE contract_id=$1`,
	} {
		if _, err := pool.Exec(ctx, q, c.ContractID); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("database accepted %q (err=%v)", q, err)
		}
	}
	var title string
	if err := pool.QueryRow(ctx, `SELECT title FROM contract_versions WHERE contract_id=$1 AND version_number=1`, c.ContractID).Scan(&title); err != nil || title != c.Title {
		t.Fatalf("stored version changed: %q %v", title, err)
	}
}

// T29: a legal hold does not expand access. Requesting a hold (and pausing the matter) leaves the access list
// unchanged and a principal outside it still cannot see the restricted matter.
func TestMatter_T29_LegalHoldDoesNotWidenAccess(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	priv := openMatter(t, s, ctx, "gc-1", domain.PrivilegePrivileged)
	sees := func(who string) bool {
		ms, err := s.ListMatters(ctx, "le-1", "", who, "2026-06-01", 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range ms {
			if m.MatterID == priv.MatterID {
				return true
			}
		}
		return false
	}
	grants := func() int {
		g, err := s.ListMatterAccess(ctx, priv.MatterID, "2026-06-01")
		if err != nil {
			t.Fatal(err)
		}
		return len(g)
	}
	if sees("hold-officer") || grants() != 0 {
		t.Fatal("precondition: outsider must not see the privileged matter")
	}
	hr, err := s.BeginHoldRequest(ctx, priv.MatterID, domain.RequestHoldRequest{Reason: "litigation", ScopeDescription: "all", Authority: "court"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishHoldRequest(ctx, hr.RequestID, "hold-1", "", a); err != nil {
		t.Fatal(err)
	}
	if sees("hold-officer") {
		t.Error("a legal hold request widened access to a privileged matter")
	}
	if _, err := s.AssignCounsel(ctx, priv.MatterID, domain.AssignCounselRequest{Kind: "INTERNAL", DisplayName: "GC", PrincipalID: "gc-1", AccessFrom: "2026-01-01"}, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PauseMatter(ctx, priv.MatterID, domain.ReasonRequest{Reason: "on hold"}, a); err != nil {
		t.Fatal(err)
	}
	if sees("hold-officer") || grants() != 0 {
		t.Error("holding the matter widened access or created a grant")
	}
	if !sees("gc-1") {
		t.Error("the opener lost access")
	}
}

// Migration 000039 up/down/up: the down removes only the guards, the second up restores them.
func TestImmutabilityGuards_MigrationUpDownUp(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := context.Background()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	c := newContract("le-gb", "drafter-1")
	if err := s.CreateContract(tenantCtx("tenant-a"), c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE contracts SET status='APPROVED' WHERE contract_id=$1`, c.ContractID); err != nil {
		t.Fatal(err)
	}
	guarded := func() bool {
		_, err := pool.Exec(ctx, `UPDATE contracts SET title='moved' WHERE contract_id=$1`, c.ContractID)
		return err != nil
	}
	if !guarded() {
		t.Fatal("up: approved contract editable")
	}
	if _, err := pool.Exec(ctx, read("000039_contract_immutability_guards.down.sql")); err != nil {
		t.Fatalf("down: %v", err)
	}
	if guarded() {
		t.Fatal("down: guard still active")
	}
	if _, err := pool.Exec(ctx, `UPDATE contracts SET title=$2 WHERE contract_id=$1`, c.ContractID, c.Title); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, read("000039_contract_immutability_guards.up.sql")); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if !guarded() {
		t.Fatal("up again: guard not restored")
	}
}
