package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// 000020 up / down / up. The down is refused while certification rows or an OWNERSHIP_SNAPSHOT_CERTIFICATION switch exist,
// and restores the one-class containment constraint when it runs.
func TestMigration000020_UpDownUp(t *testing.T) {
	pool := openTestPool(t) // every migration applied, including 000020
	ctx := context.Background()
	up := filepath.Join(migrationsDir(), "000020_cap_table_certifications.up.sql")
	down := filepath.Join(migrationsDir(), "000020_cap_table_certifications.down.sql")
	tables := func() int {
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname='public' AND tablename LIKE 'cap_table_certification%'`).Scan(&n)
		return n
	}
	if tables() != 3 {
		t.Fatalf("tables after up = %d, want 3", tables())
	}
	applyMigrationFile(t, pool, down)
	if tables() != 0 {
		t.Fatalf("tables after down = %d, want 0", tables())
	}
	var def string
	if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='ck_containment_class'`).Scan(&def); err != nil || strings.Contains(def, "OWNERSHIP_SNAPSHOT_CERTIFICATION") {
		t.Fatalf("down must restore the one-class constraint: %q %v", def, err)
	}
	applyMigrationFile(t, pool, up)
	applyMigrationFile(t, pool, up) // idempotent
	if tables() != 3 {
		t.Fatalf("tables after second up = %d, want 3", tables())
	}

	// With a certification recorded the down is refused and nothing is dropped.
	s := store.NewPgStore(pool)
	tc := tenantCtx("tenant-a")
	cl := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "ORD", Name: "Ordinary", AuthorizedQuantity: 100, VotingRights: true, CreatedBy: "secretary"}
	if err := s.CreateShareClass(tc, cl); err != nil {
		t.Fatal(err)
	}
	f := &shareFixture{s: s, ctx: tc, class: cl}
	f.run(t, domain.ShareTxnIssue, 10, "", "alice", "2026-01-10")
	cf := &certFx{shareFixture: f, pool: pool}
	cf.certify(t, "2026-03-01")
	sql, err := readFile(down)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "000020 down refused") {
		t.Fatalf("the down must be refused while certifications exist: %v", err)
	}
	if tables() != 3 {
		t.Fatal("a refused down must drop nothing")
	}
}

func readFile(p string) (string, error) {
	b, err := os.ReadFile(p)
	return string(b), err
}
