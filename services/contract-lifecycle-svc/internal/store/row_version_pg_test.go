package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool).

func asVersionConflict(t *testing.T, err error) *domain.VersionConflict {
	t.Helper()
	var vc *domain.VersionConflict
	if !errors.As(err, &vc) {
		t.Fatalf("want *domain.VersionConflict, got %v", err)
	}
	return vc
}

func TestRowVersion_ContractMatchMismatchAbsent(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "drafter-1"}

	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, au); err != nil {
		t.Fatal(err)
	}
	if c.RowVersion != 1 {
		t.Fatalf("new contract row_version = %d, want 1", c.RowVersion)
	}
	got, _ := s.GetContract(ctx, c.ContractID)
	if got.RowVersion != 1 {
		t.Fatalf("GET row_version = %d, want 1", got.RowVersion)
	}

	// mismatch: 409 material, nothing changed
	_, err := s.SubmitReview(store.WithExpectedVersion(ctx, 7), c.ContractID, au)
	if vc := asVersionConflict(t, err); vc.Current != 1 {
		t.Fatalf("conflict current = %d, want 1", vc.Current)
	}
	after, _ := s.GetContract(ctx, c.ContractID)
	if after.Status != domain.ContractStatusDraft || after.RowVersion != 1 {
		t.Fatalf("a refused command changed the contract: %s v%d", after.Status, after.RowVersion)
	}

	// match: succeeds and the response carries the new row_version
	rev, err := s.SubmitReview(store.WithExpectedVersion(ctx, 1), c.ContractID, au)
	if err != nil {
		t.Fatalf("matching expected_version refused: %v", err)
	}
	stored, _ := s.GetContract(ctx, c.ContractID)
	if rev.RowVersion <= 1 || rev.RowVersion != stored.RowVersion {
		t.Fatalf("response row_version = %d, stored = %d", rev.RowVersion, stored.RowVersion)
	}

	// the stale version no longer works
	if _, err := s.ApproveContract(store.WithExpectedVersion(ctx, 1), c.ContractID, "dec-1", store.Audit{ActorID: "lead-1"}); err == nil {
		t.Fatal("stale expected_version accepted")
	} else if vc := asVersionConflict(t, err); vc.Current != stored.RowVersion {
		t.Fatalf("conflict current = %d, want %d", vc.Current, stored.RowVersion)
	}

	// absent: behaves as before
	app, err := s.ApproveContract(ctx, c.ContractID, "dec-1", store.Audit{ActorID: "lead-1"})
	if err != nil || app.Status != domain.ContractStatusApproved || app.RowVersion <= stored.RowVersion {
		t.Fatalf("approve without expected_version: %v %+v", err, app)
	}

	// UpdateContract is a command with its own lock read: DRAFT/REVIEW only, so use a second contract
	d := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, d, au); err != nil {
		t.Fatal(err)
	}
	d.Title = "Renamed"
	if err := s.UpdateContract(store.WithExpectedVersion(ctx, 5), d, "rename", au); err == nil {
		t.Fatal("UpdateContract accepted a stale expected_version")
	} else {
		asVersionConflict(t, err)
	}
	if err := s.UpdateContract(store.WithExpectedVersion(ctx, 1), d, "rename", au); err != nil {
		t.Fatalf("UpdateContract with matching version: %v", err)
	}
	if d.RowVersion <= 1 {
		t.Fatalf("UpdateContract left row_version = %d", d.RowVersion)
	}
}

func TestRowVersion_MatterMatchMismatchAbsent(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)

	got, _ := s.GetMatter(ctx, m.MatterID)
	if got.RowVersion < 1 {
		t.Fatalf("matter row_version = %d", got.RowVersion)
	}
	amt := 10.0
	req := domain.RecordSettlementRequest{SettlementRef: "SA-1", Amount: &amt, Currency: "USD", SettledOn: "2026-03-03"}

	_, err := s.RecordSettlement(store.WithExpectedVersion(ctx, got.RowVersion+10), m.MatterID, req, a)
	if vc := asVersionConflict(t, err); vc.Current != got.RowVersion {
		t.Fatalf("conflict current = %d, want %d", vc.Current, got.RowVersion)
	}
	same, _ := s.GetMatter(ctx, m.MatterID)
	if same.Status != got.Status || same.RowVersion != got.RowVersion {
		t.Fatalf("a refused command changed the matter: %s v%d", same.Status, same.RowVersion)
	}

	set, err := s.RecordSettlement(store.WithExpectedVersion(ctx, got.RowVersion), m.MatterID, req, a)
	if err != nil || set.RowVersion <= got.RowVersion {
		t.Fatalf("matching expected_version: %v %+v", err, set)
	}

	// absent: unchanged behaviour, still bumps
	p, err := s.ClassifyPrivilege(ctx, m.MatterID, domain.ClassifyPrivilegeRequest{PrivilegeClass: domain.PrivilegePrivileged, Reason: "advice"}, a)
	if err != nil || p.RowVersion <= set.RowVersion {
		t.Fatalf("classify without expected_version: %v %+v", err, p)
	}
	// the state routes share the lock
	if _, err := s.PauseMatter(store.WithExpectedVersion(ctx, set.RowVersion), m.MatterID, domain.ReasonRequest{Reason: "waiting"}, a); err == nil {
		t.Fatal("PauseMatter accepted a stale expected_version")
	} else {
		asVersionConflict(t, err)
	}
}

func TestRowVersion_IPAssetMatchMismatchAbsent(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPPending, nil)

	cur, _ := s.GetIPAsset(ctx, a.AssetID, "2025-06-01")
	if cur.RowVersion != 1 {
		t.Fatalf("new asset row_version = %d, want 1", cur.RowVersion)
	}
	reg := domain.RecordRegistrationRequest{RegistrationNo: "R-9", RegisteredOn: "2025-02-01", ExpiresOn: "2030-01-01", EvidenceRef: "cert-9"}

	_, err := s.RecordIPRegistration(store.WithExpectedVersion(ctx, 3), a.AssetID, reg, "2025-06-01", au)
	if vc := asVersionConflict(t, err); vc.Current != 1 {
		t.Fatalf("conflict current = %d, want 1", vc.Current)
	}
	same, _ := s.GetIPAsset(ctx, a.AssetID, "2025-06-01")
	if same.Status != domain.IPPending || same.RowVersion != 1 {
		t.Fatalf("a refused command changed the asset: %s v%d", same.Status, same.RowVersion)
	}

	got, err := s.RecordIPRegistration(store.WithExpectedVersion(ctx, 1), a.AssetID, reg, "2025-06-01", au)
	if err != nil || got.Status != domain.IPRegistered || got.RowVersion <= 1 {
		t.Fatalf("matching expected_version: %v %+v", err, got)
	}

	// absent: unchanged
	b := newIPAsset(t, s, ctx, domain.IPPending, nil)
	if _, err := s.RecordIPRegistration(ctx, b.AssetID, reg, "2025-06-01", au); err != nil {
		t.Fatalf("absent expected_version: %v", err)
	}
}

// 000024 must reverse cleanly and re-apply, leaving the tenant policies in place.
func TestRowVersion_MigrationDownUpRoundTrip(t *testing.T) {
	pool := openTestPool(t)
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	run := func(name string) {
		t.Helper()
		sql, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	countCols := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE column_name = 'row_version'
			AND table_name IN ('contracts','legal_matters','ip_assets') AND is_nullable = 'NO' AND column_default = '1'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	countTriggers := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'trg\_%\_row\_version' AND NOT tgisinternal`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	policies := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE tablename IN ('contracts','legal_matters','ip_assets')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	rls := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('contracts','legal_matters','ip_assets') AND relrowsecurity`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if countCols() != 3 || countTriggers() != 3 {
		t.Fatalf("after up: columns=%d triggers=%d, want 3/3", countCols(), countTriggers())
	}
	pol, rl := policies(), rls()

	run("000024_row_version.down.sql")
	if countCols() != 0 || countTriggers() != 0 {
		t.Fatalf("after down: columns=%d triggers=%d, want 0/0", countCols(), countTriggers())
	}
	run("000024_row_version.up.sql")
	if countCols() != 3 || countTriggers() != 3 {
		t.Fatalf("after re-up: columns=%d triggers=%d, want 3/3", countCols(), countTriggers())
	}
	if policies() != pol || rls() != rl || rl != 3 {
		t.Fatalf("RLS changed across the round trip: policies %d->%d, rls-enabled %d->%d", pol, policies(), rl, rls())
	}

	// the trigger bumps once per UPDATE
	s := store.NewPgStore(pool)
	c := newContract("le-us", "d")
	if err := s.CreateContract(tenantCtx("tenant-a"), c, store.Audit{ActorID: "d"}); err != nil {
		t.Fatal(err)
	}
	var v int64
	if err := pool.QueryRow(ctx, `UPDATE contracts SET updated_at = now() WHERE contract_id = $1 RETURNING row_version`, c.ContractID).Scan(&v); err != nil || v != 2 {
		t.Fatalf("row_version after one UPDATE = %d (%v), want 2", v, err)
	}
}
