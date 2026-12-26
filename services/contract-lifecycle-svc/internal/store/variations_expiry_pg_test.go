package store_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool).

// makeEffective creates a contract and forces it to EFFECTIVE with the given
// end date and auto-renew flag, bypassing the lifecycle so the test can focus
// on what comes after it.
func makeEffective(t *testing.T, pool *pgxpool.Pool, s *store.PgStore, tenant, title string, endsOn *string, autoRenew bool) *domain.Contract {
	t.Helper()
	c := newContract("le-gb", "drafter-1")
	c.Title = title
	if err := s.CreateContract(tenantCtx(tenant), c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE contracts SET status='EFFECTIVE', auto_renew=$1, effective_to=$2::date WHERE contract_id=$3 AND tenant_id=$4`,
		autoRenew, endsOn, c.ContractID, tenant); err != nil {
		t.Fatalf("force effective: %v", err)
	}
	got, err := s.GetContract(tenantCtx(tenant), c.ContractID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func sp(s string) *string { return &s }

func TestPgStore_Variation_ProposeApproveApplyAndStale(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	c := makeEffective(t, pool, s, "tenant-a", "Original", nil, false)

	propose := func(title string) *domain.Variation {
		req := &domain.ProposeVariationRequest{Reason: "uplift", Title: sp(title)}
		if err := req.Validate(); err != nil {
			t.Fatal(err)
		}
		v, err := s.CreateVariation(ctx, req, c.ContractID, store.Audit{ActorID: "drafter-1"})
		if err != nil {
			t.Fatalf("propose: %v", err)
		}
		return v
	}
	v1, v2 := propose("First"), propose("Second")

	// Proposing changed nothing.
	if got, _ := s.GetContract(ctx, c.ContractID); got.Title != "Original" || got.Version != c.Version {
		t.Fatalf("proposing must not change the contract, got %q v%d", got.Title, got.Version)
	}
	// SoD at the write.
	if _, err := s.DecideVariation(ctx, c.ContractID, v1.VariationID, domain.VariationDecisionApprove, "", store.Audit{ActorID: "drafter-1"}); !errors.Is(err, domain.ErrVariationSelfDecision) {
		t.Fatalf("proposer approving: got %v, want ErrVariationSelfDecision", err)
	}
	// Applying before approval is refused.
	if _, _, err := s.ApplyVariation(ctx, c.ContractID, v1.VariationID, store.Audit{ActorID: "counsel-2"}); !errors.Is(err, domain.ErrVariationNotDecidable) {
		t.Fatalf("apply unapproved: got %v", err)
	}
	for _, v := range []*domain.Variation{v1, v2} {
		if _, err := s.DecideVariation(ctx, c.ContractID, v.VariationID, domain.VariationDecisionApprove, "ok", store.Audit{ActorID: "counsel-2"}); err != nil {
			t.Fatalf("approve: %v", err)
		}
	}
	sums, err := s.SummariseVariations(ctx, []string{c.ContractID, "ctr-none"})
	if err != nil || sums[c.ContractID].Approved != 2 || sums[c.ContractID].Proposed != 0 {
		t.Fatalf("summary: %+v err=%v", sums, err)
	}

	applied, av, err := s.ApplyVariation(ctx, c.ContractID, v1.VariationID, store.Audit{ActorID: "counsel-2"})
	if err != nil || applied.Title != "First" || applied.Version != c.Version+1 || av.Status != domain.VariationStatusApplied {
		t.Fatalf("apply: %+v %+v err=%v", applied, av, err)
	}
	// v2 was written against the old version: refused, and nothing changes.
	if _, _, err := s.ApplyVariation(ctx, c.ContractID, v2.VariationID, store.Audit{ActorID: "counsel-2"}); !errors.Is(err, domain.ErrVariationStale) {
		t.Fatalf("stale apply: got %v, want ErrVariationStale", err)
	}
	if got, _ := s.GetContract(ctx, c.ContractID); got.Title != "First" {
		t.Fatalf("stale variation must not be written, title=%q", got.Title)
	}
	// Another tenant cannot see or decide it.
	if _, err := s.DecideVariation(tenantCtx("tenant-b"), c.ContractID, v2.VariationID, domain.VariationDecisionReject, "", store.Audit{ActorID: "x"}); err == nil {
		t.Fatal("another tenant must not reach the variation")
	}
	var versions, events int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM contract_versions WHERE contract_id=$1`, c.ContractID).Scan(&versions)
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_id=$1 AND event_type='contract.variation.applied'`, c.ContractID).Scan(&events)
	if events != 1 || versions < 2 {
		t.Fatalf("expected 1 applied event and a version snapshot, got events=%d versions=%d", events, versions)
	}
}

// rlsPool connects as a non-superuser so row-level security applies; a
// superuser would bypass it and the test would prove nothing about the policy.
func rlsPool(t *testing.T, super *pgxpool.Pool, dsn string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		// A reused database keeps the previous run's grants to this role; DROP ROLE refuses while they exist,
		// which silently skipped the RLS tests.
		`DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='cl_app_test') THEN DROP OWNED BY cl_app_test; END IF; END $$`,
		`DROP ROLE IF EXISTS cl_app_test`,
		`CREATE ROLE cl_app_test LOGIN PASSWORD 'pw' NOSUPERUSER NOBYPASSRLS`,
		`GRANT ALL ON ALL TABLES IN SCHEMA public TO cl_app_test`,
	} {
		if _, err := super.Exec(ctx, q); err != nil {
			t.Skipf("cannot create a non-superuser role to test RLS: %v", err)
		}
	}
	u, _ := url.Parse(dsn)
	u.User = url.UserPassword("cl_app_test", "pw")
	p, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestPgStore_ExpireDueContracts(t *testing.T) {
	super := openTestPool(t)
	seed := store.NewPgStore(super)
	past, future := "2026-11-30", "2027-06-30"
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	dueA := makeEffective(t, super, seed, "tenant-a", "due A", &past, false)
	dueB := makeEffective(t, super, seed, "tenant-b", "due B", &past, false)
	renewing := makeEffective(t, super, seed, "tenant-a", "auto renews", &past, true)
	running := makeEffective(t, super, seed, "tenant-a", "still running", &future, false)
	openEnded := makeEffective(t, super, seed, "tenant-a", "open ended", nil, false)
	endsToday := makeEffective(t, super, seed, "tenant-a", "ends today", sp("2026-12-09"), false)

	app := rlsPool(t, super, mustDSN(t))
	s := store.NewPgStore(app)

	// Sanity: without the scan context the app role cannot see across tenants.
	var visible int
	if err := app.QueryRow(context.Background(), `SELECT count(*) FROM contracts`).Scan(&visible); err != nil || visible != 0 {
		t.Fatalf("RLS should hide every row from an unscoped app role, saw %d err=%v", visible, err)
	}

	n, err := s.ExpireDueContracts(context.Background(), now, 100)
	if err != nil || n != 2 {
		t.Fatalf("expired %d err=%v, want 2 (one per tenant)", n, err)
	}
	status := func(tenant string, c *domain.Contract) domain.ContractStatus {
		got, err := seed.GetContract(tenantCtx(tenant), c.ContractID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Status
	}
	for name, tc := range map[string]struct {
		tenant string
		c      *domain.Contract
		want   domain.ContractStatus
	}{
		"due A":       {"tenant-a", dueA, domain.ContractStatusExpired},
		"due B":       {"tenant-b", dueB, domain.ContractStatusExpired},
		"auto renews": {"tenant-a", renewing, domain.ContractStatusEffective},
		"running":     {"tenant-a", running, domain.ContractStatusEffective},
		"open ended":  {"tenant-a", openEnded, domain.ContractStatusEffective},
		"ends today":  {"tenant-a", endsToday, domain.ContractStatusEffective},
	} {
		if got := status(tc.tenant, tc.c); got != tc.want {
			t.Errorf("%s: status %s, want %s", name, got, tc.want)
		}
	}
	got, _ := seed.GetContract(tenantCtx("tenant-a"), dueA.ContractID)
	if got.Version != dueA.Version+1 {
		t.Errorf("expiry should bump the version: %d -> %d", dueA.Version, got.Version)
	}
	var events int
	_ = super.QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE event_type='contract.expired' AND actor_id=$1`, store.ExpirySystemActor).Scan(&events)
	if events != 2 {
		t.Errorf("expected 2 contract.expired events from the system actor, got %d", events)
	}
	// Idempotent: a second pass finds nothing.
	if n, err := s.ExpireDueContracts(context.Background(), now, 100); err != nil || n != 0 {
		t.Errorf("second pass expired %d err=%v, want 0", n, err)
	}
}

func mustDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	return dsn
}
