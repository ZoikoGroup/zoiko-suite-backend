package store_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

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
	applyMigrationFile(t, pool, filepath.Join(migrationsDir(), "000022_cap_table_certification_directive83.down.sql")) // 000022 sits on top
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
	applyMigrationFile(t, pool, filepath.Join(migrationsDir(), "000022_cap_table_certification_directive83.up.sql"))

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

// 000022 (directive 083 C10 / E4) up / down / up. The down is refused while any suspension, revocation request, manifest or
// attestation record exists, and restores the 000020 guard when it runs.
func TestMigration000022_UpDownUp(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	up := filepath.Join(migrationsDir(), "000022_cap_table_certification_directive83.up.sql")
	down := filepath.Join(migrationsDir(), "000022_cap_table_certification_directive83.down.sql")
	cols := func() int {
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name='cap_table_certifications'
			AND column_name IN ('population_manifest_ref','attestation_statement','suspended_by','suspended_at','suspend_reason',
			'suspend_evidence_ref','revoke_requested_by','revoke_requested_at','revoke_request_reason')`).Scan(&n)
		return n
	}
	if cols() != 9 {
		t.Fatalf("columns after up = %d, want 9", cols())
	}
	applyMigrationFile(t, pool, down)
	if cols() != 0 {
		t.Fatalf("columns after down = %d, want 0", cols())
	}
	var def string
	if err := pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='ck_cap_cert_status'`).Scan(&def); err != nil || strings.Contains(def, "SUSPENDED") {
		t.Fatalf("down must restore the 000020 status constraint: %q %v", def, err)
	}
	applyMigrationFile(t, pool, up)
	applyMigrationFile(t, pool, up) // idempotent
	if cols() != 9 {
		t.Fatalf("columns after second up = %d, want 9", cols())
	}

	// With a suspension recorded the down is refused and nothing is dropped.
	cf := newCertFxOn(t, pool)
	cert := cf.certify(t, "2026-03-01")
	if _, err := cf.s.SuspendCertification(cf.ctx, cert.CertificationID, "officer", domain.SuspendCertificationRequest{Reason: "r", EvidenceRef: "e"}); err != nil {
		t.Fatal(err)
	}
	sql, err := readFile(down)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "000022 down refused") {
		t.Fatalf("the down must be refused while suspension records exist: %v", err)
	}
	if cols() != 9 {
		t.Fatal("a refused down must drop nothing")
	}
}

// newCertFxOn builds the certification fixture on an already prepared pool (it must not reset the schema).
func newCertFxOn(t *testing.T, pool *pgxpool.Pool) *certFx {
	t.Helper()
	s := store.NewPgStore(pool)
	tc := tenantCtx("tenant-a")
	cl := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "ORD", Name: "Ordinary", AuthorizedQuantity: 1000, VotingRights: true, CreatedBy: "secretary"}
	if err := s.CreateShareClass(tc, cl); err != nil {
		t.Fatal(err)
	}
	f := &shareFixture{s: s, ctx: tc, class: cl}
	f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	return &certFx{shareFixture: f, pool: pool}
}
