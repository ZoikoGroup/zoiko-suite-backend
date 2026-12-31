package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool).

func setNotice(t *testing.T, pool *pgxpool.Pool, c *domain.Contract, days *int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE contracts SET renewal_notice_days=$1 WHERE contract_id=$2`, days, c.ContractID); err != nil {
		t.Fatal(err)
	}
}

func ip(n int) *int { return &n }

func countEvents(t *testing.T, pool *pgxpool.Pool, typ, aggregate string) int {
	t.Helper()
	var n int
	q := `SELECT count(*) FROM outbox_events WHERE event_type=$1`
	args := []any{typ}
	if aggregate != "" {
		q += ` AND aggregate_id=$2`
		args = append(args, aggregate)
	}
	if err := pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPgStore_RenewalNotices_OncePerEndDateTenantScopedEventsOnly(t *testing.T) {
	super := openTestPool(t)
	seed := store.NewPgStore(super)
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

	dueA := makeEffective(t, super, seed, "tenant-a", "due A", sp("2027-01-10"), false)
	dueB := makeEffective(t, super, seed, "tenant-b", "due B", sp("2027-01-10"), false)
	renewing := makeEffective(t, super, seed, "tenant-a", "auto renews", sp("2027-01-05"), true)
	notYet := makeEffective(t, super, seed, "tenant-a", "not yet", sp("2027-06-30"), false)
	noNotice := makeEffective(t, super, seed, "tenant-a", "no notice days", sp("2027-01-10"), false)
	lapsed := makeEffective(t, super, seed, "tenant-a", "already past its end", sp("2026-12-01"), false)
	terminated := makeEffective(t, super, seed, "tenant-a", "terminated", sp("2027-01-10"), false)
	endsToday := makeEffective(t, super, seed, "tenant-a", "ends today, zero notice", sp("2026-12-18"), false)
	for _, c := range []*domain.Contract{dueA, dueB, notYet, lapsed, terminated} {
		setNotice(t, super, c, ip(30))
	}
	setNotice(t, super, renewing, ip(60))
	setNotice(t, super, endsToday, ip(0))
	_ = noNotice
	if _, err := super.Exec(context.Background(), `UPDATE contracts SET status='TERMINATED' WHERE contract_id=$1`, terminated.ContractID); err != nil {
		t.Fatal(err)
	}

	app := rlsPool(t, super, mustDSN(t))
	s := store.NewPgStore(app)
	dueA, _ = seed.GetContract(tenantCtx("tenant-a"), dueA.ContractID) // as it stands once its notice period is set

	n, err := s.SweepRenewalNotices(context.Background(), now, 100)
	if err != nil || n != 4 {
		t.Fatalf("first sweep wrote %d (err %v), want 4 (dueA, dueB, renewing, endsToday)", n, err)
	}
	if got := countEvents(t, super, "contract.renewal_notice_due", ""); got != 4 {
		t.Fatalf("events = %d, want 4", got)
	}
	for _, c := range []*domain.Contract{notYet, noNotice, lapsed, terminated} {
		if countEvents(t, super, "contract.renewal_notice_due", c.ContractID) != 0 {
			t.Errorf("%s must not be announced", c.Title)
		}
	}

	// Idempotent: nothing more on the next pass, and no duplicate events.
	if n, err := s.SweepRenewalNotices(context.Background(), now.Add(time.Hour), 100); err != nil || n != 0 {
		t.Fatalf("second sweep wrote %d (err %v), want 0", n, err)
	}
	if got := countEvents(t, super, "contract.renewal_notice_due", ""); got != 4 {
		t.Fatalf("events after a second pass = %d, want 4", got)
	}

	// Events only: the contract itself is untouched (status, version, row_version, updated_at).
	got, _ := seed.GetContract(tenantCtx("tenant-a"), dueA.ContractID)
	if got.Status != domain.ContractStatusEffective || got.Version != dueA.Version || got.RowVersion != dueA.RowVersion {
		t.Fatalf("the notice changed the contract: %+v -> %+v", dueA, got)
	}

	// The event is the tenant's own, system-attributed, and says whether the contract auto-renews.
	var tenant, actor string
	var payload []byte
	if err := super.QueryRow(context.Background(),
		`SELECT tenant_id, actor_id, payload FROM outbox_events WHERE event_type='contract.renewal_notice_due' AND aggregate_id=$1`, renewing.ContractID).
		Scan(&tenant, &actor, &payload); err != nil {
		t.Fatal(err)
	}
	if tenant != "tenant-a" || actor != store.RenewalNoticeActor {
		t.Fatalf("tenant=%s actor=%s", tenant, actor)
	}
	var env struct {
		Type string `json:"type"`
		Data struct {
			EndDate   string `json:"end_date"`
			AutoRenew bool   `json:"auto_renew"`
			Days      int    `json:"renewal_notice_days"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		t.Fatal(err)
	}
	if !env.Data.AutoRenew || env.Data.EndDate != "2027-01-05" || env.Data.Days != 60 {
		t.Fatalf("payload: %s", payload)
	}
	if env.Type != "com.zoikosuite.legal.contract.renewal-notice-issued" {
		t.Errorf("canonical type = %q", env.Type)
	}
}

func TestPgStore_RenewalNotices_ReannouncedForANewEndDate(t *testing.T) {
	super := openTestPool(t)
	seed := store.NewPgStore(super)
	app := rlsPool(t, super, mustDSN(t))
	s := store.NewPgStore(app)
	c := makeEffective(t, super, seed, "tenant-a", "renewed", sp("2027-01-10"), false)
	setNotice(t, super, c, ip(30))

	d1 := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	if n, err := s.SweepRenewalNotices(context.Background(), d1, 10); err != nil || n != 1 {
		t.Fatalf("first: %d %v", n, err)
	}
	if _, err := super.Exec(context.Background(), `UPDATE contracts SET effective_to='2027-03-01', renewed_at=now() WHERE contract_id=$1`, c.ContractID); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.SweepRenewalNotices(context.Background(), d1, 10); n != 0 {
		t.Fatalf("not yet inside the window of the new date: %d", n)
	}
	d2 := time.Date(2027, 2, 5, 0, 0, 0, 0, time.UTC)
	if n, err := s.SweepRenewalNotices(context.Background(), d2, 10); err != nil || n != 1 {
		t.Fatalf("new end date must be announced: %d %v", n, err)
	}
	if got := countEvents(t, super, "contract.renewal_notice_due", c.ContractID); got != 2 {
		t.Fatalf("events = %d, want 2 (one per end date)", got)
	}
	// The marker rows are append-only.
	if _, err := super.Exec(context.Background(), `UPDATE contract_renewal_notices SET auto_renew = NOT auto_renew`); err == nil {
		t.Fatal("a notice marker was rewritten")
	}
	if _, err := super.Exec(context.Background(), `DELETE FROM contract_renewal_notices`); err == nil {
		t.Fatal("a notice marker was deleted")
	}
}

func TestPgStore_Expire_LeavesAContractUnderALiveMatterAlone(t *testing.T) {
	super := openTestPool(t)
	seed := store.NewPgStore(super)
	app := rlsPool(t, super, mustDSN(t))
	s := store.NewPgStore(app)
	ctxA := tenantCtx("tenant-a")
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

	disputed := makeEffective(t, super, seed, "tenant-a", "disputed", sp("2026-11-30"), false)
	free := makeEffective(t, super, seed, "tenant-a", "free", sp("2026-11-30"), false)

	m := &domain.Matter{LegalEntityID: "le-gb", MatterType: domain.MatterType("COMMERCIAL"), Title: "Dispute", PrivilegeClass: domain.PrivilegeStandard, ContractID: disputed.ContractID}
	if err := seed.OpenMatter(ctxA, m, store.Audit{ActorID: "gc"}); err != nil {
		t.Fatalf("open matter: %v", err)
	}

	n, err := s.ExpireDueContracts(context.Background(), now, 100)
	if err != nil || n != 1 {
		t.Fatalf("expired %d (err %v), want only the contract with no live matter", n, err)
	}
	if g, _ := seed.GetContract(ctxA, disputed.ContractID); g.Status != domain.ContractStatusEffective || g.Version != disputed.Version {
		t.Fatalf("a contract under a live matter was changed: %+v", g)
	}
	if g, _ := seed.GetContract(ctxA, free.ContractID); g.Status != domain.ContractStatusExpired {
		t.Fatalf("the free contract should have expired: %s", g.Status)
	}

	// Put the matter on hold: still live, still left alone.
	if _, err := seed.PauseMatter(ctxA, m.MatterID, domain.ReasonRequest{Reason: "stay of proceedings"}, store.Audit{ActorID: "gc"}); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.ExpireDueContracts(context.Background(), now, 100); n != 0 {
		t.Fatalf("a matter ON_HOLD still protects the contract: expired %d", n)
	}
	// Close it: the contract is no longer protected and the next pass expires it.
	au := store.Audit{ActorID: "gc"}
	if _, err := seed.ResumeMatter(ctxA, m.MatterID, domain.ReasonRequest{Reason: "stay lifted"}, au); err != nil {
		t.Fatal(err)
	}
	if _, err := seed.CloseMatter(ctxA, m.MatterID, domain.CloseMatterRequest{CloseBasis: "settled"}, 0, au); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ExpireDueContracts(context.Background(), now, 100); err != nil || n != 1 {
		t.Fatalf("after the matter closed: expired %d (err %v)", n, err)
	}
	if g, _ := seed.GetContract(ctxA, disputed.ContractID); g.Status != domain.ContractStatusExpired {
		t.Fatalf("status = %s", g.Status)
	}
}

func TestPgStore_ReferenceChecks_AppendOnlyLatestWinsTenantScoped(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "drafter-1"}
	c := mustDraft(t, s, ctx)

	err := s.RecordReferenceChecks(ctx, c.ContractID, []domain.ReferenceCheck{
		{Kind: domain.RefTemplate, Value: "tpl-1", Status: domain.RefNotChecked, Reason: "clause-template-svc is not configured"},
		{Kind: domain.RefJurisdiction, Value: "GB", Status: domain.RefVerified},
	}, au)
	if err != nil {
		t.Fatal(err)
	}
	// A later, successful check of the template supersedes the NOT_CHECKED one; history keeps both.
	time.Sleep(5 * time.Millisecond)
	if err := s.RecordReferenceChecks(ctx, c.ContractID, []domain.ReferenceCheck{{Kind: domain.RefTemplate, Value: "tpl-1", Status: domain.RefVerified}}, au); err != nil {
		t.Fatal(err)
	}
	cur, err := s.ListReferenceChecks(ctx, c.ContractID, true)
	if err != nil || len(cur) != 2 {
		t.Fatalf("current = %+v (err %v)", cur, err)
	}
	for _, ck := range cur {
		if ck.Status != domain.RefVerified {
			t.Errorf("%s: %s, the latest check should be current", ck.Kind, ck.Status)
		}
	}
	all, _ := s.ListReferenceChecks(ctx, c.ContractID, false)
	if len(all) != 3 {
		t.Fatalf("history = %d rows, want 3", len(all))
	}
	if other, _ := s.ListReferenceChecks(tenantCtx("tenant-b"), c.ContractID, true); len(other) != 0 {
		t.Fatalf("cross-tenant read leaked %d checks", len(other))
	}
	if err := s.RecordReferenceChecks(tenantCtx("tenant-b"), c.ContractID, []domain.ReferenceCheck{{Kind: domain.RefTemplate, Value: "x", Status: domain.RefVerified}}, au); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("recording against another tenant's contract: %v", err)
	}

	// The database refuses a NOT_CHECKED or MISMATCH check that does not say why, and any rewrite.
	if err := s.RecordReferenceChecks(ctx, c.ContractID, []domain.ReferenceCheck{{Kind: domain.RefTemplate, Value: "t", Status: domain.RefNotChecked}}, au); err == nil {
		t.Fatal("a NOT_CHECKED check with no reason was stored")
	}
	if err := s.RecordReferenceChecks(ctx, c.ContractID, []domain.ReferenceCheck{{Kind: "BOGUS", Value: "t", Status: domain.RefVerified}}, au); err == nil {
		t.Fatal("an unknown reference kind was stored")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE contract_reference_checks SET status='VERIFIED'`); err == nil {
		t.Fatal("a stored reference check was rewritten")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM contract_reference_checks`); err == nil {
		t.Fatal("a stored reference check was deleted")
	}
}

func TestPgStore_ApprovedDigest(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	c := mustApproved(t, s, ctx, "vault-1", hashA)
	if d, err := s.GetApprovedDigest(ctx, c.ContractID); err != nil || d != hashA {
		t.Fatalf("digest = %q (%v)", d, err)
	}
	plain := mustDraft(t, s, ctx)
	if d, err := s.GetApprovedDigest(ctx, plain.ContractID); err != nil || d != "" {
		t.Fatalf("unsealed digest = %q (%v)", d, err)
	}
	if _, err := s.GetApprovedDigest(tenantCtx("tenant-b"), c.ContractID); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("cross-tenant: %v", err)
	}
}

func TestPgStore_ClauseLink_DeviationVersionAndRisk(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "drafter-1"}
	ver, st, h, high, low := 3, "ACTIVE", hashA, "CRITICAL", "LOW"

	c := mustDraft(t, s, ctx)
	l1, err := s.LinkClause(ctx, c.ContractID, domain.LinkClauseRequest{ClauseID: "cl-risky", Deviation: true},
		domain.ClauseSnapshot{Check: "ACTIVE", Version: &ver, Status: &st, TextHash: &h, Risk: &high}, au)
	if err != nil {
		t.Fatal(err)
	}
	if l1.RiskCheck != "VERIFIED" || l1.RiskLevel == nil || *l1.RiskLevel != "CRITICAL" || !l1.Deviation || l1.ContractVersion == nil || *l1.ContractVersion != c.Version {
		t.Fatalf("link = %+v", l1)
	}
	l2, err := s.LinkClause(ctx, c.ContractID, domain.LinkClauseRequest{ClauseID: "cl-low"},
		domain.ClauseSnapshot{Check: "ACTIVE", Version: &ver, Status: &st, TextHash: &h, Risk: &low}, au)
	if err != nil || l2.Deviation {
		t.Fatalf("low link: %+v %v", l2, err)
	}
	// The service was not asked: risk is NOT_CHECKED with a reason and no level, never a default.
	l3, err := s.LinkClause(ctx, c.ContractID, domain.LinkClauseRequest{ClauseID: "cl-unknown"}, domain.ClauseSnapshot{}, au)
	if err != nil || l3.RiskCheck != "NOT_CHECKED" || l3.RiskLevel != nil || l3.RiskCheckReason == nil || *l3.RiskCheckReason == "" {
		t.Fatalf("unchecked link: %+v %v", l3, err)
	}
	links, _ := s.ListClauseLinks(ctx, c.ContractID, false)
	if got := domain.HighRiskClauseCount(links); got != 1 {
		t.Fatalf("high-risk count = %d, want 1 (NOT_CHECKED is not counted as risky or as safe)", got)
	}
	if got := domain.DeviatingClauseCount(links); got != 1 {
		t.Fatalf("deviating count = %d", got)
	}

	// Removal is append-only history: the link stays, end-dated, and drops out of the live counts.
	if _, err := s.RemoveClauseLink(ctx, c.ContractID, l1.LinkID, "replaced", au); err != nil {
		t.Fatal(err)
	}
	links, _ = s.ListClauseLinks(ctx, c.ContractID, false)
	all, _ := s.ListClauseLinks(ctx, c.ContractID, true)
	if domain.HighRiskClauseCount(links) != 0 || len(all) != 3 || len(links) != 2 {
		t.Fatalf("after removal: live=%d all=%d high=%d", len(links), len(all), domain.HighRiskClauseCount(links))
	}
	if n := countEvents(t, pool, "contract.clause_linked", c.ContractID); n != 3 {
		t.Fatalf("clause_linked events = %d", n)
	}

	// The copied risk and the deviation flag cannot be edited, and a level needs a verified source.
	for _, q := range []string{
		`UPDATE contract_clauses SET risk_level='LOW' WHERE link_id='` + l3.LinkID + `'`,
		`UPDATE contract_clauses SET risk_check='VERIFIED', risk_level='LOW' WHERE link_id='` + l3.LinkID + `'`,
		`UPDATE contract_clauses SET deviation = NOT deviation WHERE link_id='` + l2.LinkID + `'`,
		`UPDATE contract_clauses SET contract_version = 99 WHERE link_id='` + l2.LinkID + `'`,
		`UPDATE contract_clauses SET risk_level='EXTREME', risk_check='VERIFIED' WHERE link_id='` + l2.LinkID + `'`,
	} {
		if _, err := pool.Exec(context.Background(), q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	// Another tenant's clause usage never includes these links.
	if use, _ := s.ListClauseUsage(tenantCtx("tenant-b"), "cl-low"); len(use) != 0 {
		t.Fatalf("cross-tenant usage leaked %d rows", len(use))
	}
	use, err := s.ListClauseUsage(ctx, "cl-low")
	if err != nil || len(use) != 1 || use[0].RiskLevel == nil || *use[0].RiskLevel != "LOW" {
		t.Fatalf("usage = %+v (%v)", use, err)
	}
}
