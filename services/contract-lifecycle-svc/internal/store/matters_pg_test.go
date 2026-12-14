package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

func openMatter(t *testing.T, s *store.PgStore, ctx context.Context, actor string, class domain.PrivilegeClass) *domain.Matter {
	t.Helper()
	m := &domain.Matter{LegalEntityID: "le-1", MatterType: domain.MatterType("LITIGATION"), Title: "Acme v Zoiko", PrivilegeClass: class}
	if err := s.OpenMatter(ctx, m, store.Audit{ActorID: actor}); err != nil {
		t.Fatalf("open matter: %v", err)
	}
	return m
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', 'tenant-a', true)"); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, sql)
	return err
}

func TestMatter_OpenCounselActivatesAndEmits(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1", CorrelationID: "corr-1"}

	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)
	if m.Status != domain.MatterOpen || !strings.HasPrefix(m.MatterID, "mtr-") {
		t.Fatalf("new matter: %+v", m)
	}
	if _, err := s.AssignCounsel(ctx, m.MatterID, domain.AssignCounselRequest{Kind: "INTERNAL", DisplayName: "GC", AccessFrom: "2026-01-01"}, a); err != nil {
		t.Fatalf("assign counsel: %v", err)
	}
	got, _ := s.GetMatter(ctx, m.MatterID)
	if got.Status != domain.MatterActive {
		t.Fatalf("first counsel should activate the matter, got %s", got.Status)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_type = 'matter' AND aggregate_id = $1`, m.MatterID).Scan(&n); err != nil || n != 2 {
		t.Fatalf("outbox events for the matter = %d (%v), want 2 (opened, counsel_assigned)", n, err)
	}
	evs, _ := s.ListMatterEvents(ctx, m.MatterID)
	if len(evs) != 2 || evs[0].EventType != "matter.opened" {
		t.Fatalf("history: %+v", evs)
	}
}

func TestMatter_OpenRejectsForeignContract(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	m := &domain.Matter{LegalEntityID: "le-1", MatterType: domain.MatterType("COMMERCIAL"), Title: "x", PrivilegeClass: domain.PrivilegeStandard, ContractID: "no-such"}
	if err := s.OpenMatter(ctx, m, store.Audit{ActorID: "u"}); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("matter linked to a contract that does not exist: %v", err)
	}
	c := newContract("le-other", "u")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "u"}); err != nil {
		t.Fatal(err)
	}
	m.ContractID = c.ContractID // exists, but belongs to another legal entity
	if err := s.OpenMatter(ctx, m, store.Audit{ActorID: "u"}); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("matter linked to another entity's contract: %v", err)
	}
	m.LegalEntityID = "le-other"
	if err := s.OpenMatter(ctx, m, store.Audit{ActorID: "u"}); err != nil {
		t.Fatalf("matter linked to its own entity's contract: %v", err)
	}
}

func TestMatter_RestrictedMattersListedOnlyToAccessList(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	std := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)
	priv := openMatter(t, s, ctx, "gc-1", domain.PrivilegePrivileged)
	if _, err := s.AssignCounsel(ctx, priv.MatterID, domain.AssignCounselRequest{Kind: "EXTERNAL", DisplayName: "Firm", PrincipalID: "ext-1",
		AccessFrom: "2026-01-01", AccessUntil: "2026-06-30", Scope: "arbitration"}, store.Audit{ActorID: "gc-1"}); err != nil {
		t.Fatal(err)
	}
	ids := func(who, today string) map[string]bool {
		l, err := s.ListMatters(ctx, "le-1", "", who, today, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, m := range l {
			out[m.MatterID] = true
		}
		return out
	}
	if g := ids("stranger", "2026-03-01"); !g[std.MatterID] || g[priv.MatterID] {
		t.Errorf("stranger sees %v: want only the standard matter", g)
	}
	if g := ids("gc-1", "2026-03-01"); !g[std.MatterID] || !g[priv.MatterID] {
		t.Errorf("opener sees %v: want both", g)
	}
	if g := ids("ext-1", "2026-03-01"); !g[priv.MatterID] {
		t.Errorf("external counsel inside window does not see the matter: %v", g)
	}
	if g := ids("ext-1", "2026-07-01"); g[priv.MatterID] {
		t.Errorf("external counsel after the window still sees the matter: %v", g)
	}
	// another tenant sees nothing at all
	other, _ := s.ListMatters(tenantCtx("tenant-b"), "le-1", "", "gc-1", "2026-03-01", 50, 0)
	if len(other) != 0 {
		t.Errorf("tenant-b sees %d of tenant-a's matters", len(other))
	}
}

func TestMatter_DeadlinesNeedEvidenceAndBlockClose(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)

	d, err := s.AddDeadline(ctx, m.MatterID, domain.AddDeadlineRequest{Title: "File defence", DueDate: "2026-02-01", Basis: "Court order 12"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "done"}, 0, a); !errors.Is(err, domain.ErrMatterCloseBlocked) {
		t.Fatalf("close with an open deadline: %v", err)
	}
	// the database itself refuses a completion without evidence
	if err := mustExec(t, pool, `UPDATE legal_matter_deadlines SET status='COMPLETED', completed_on='2026-01-30', completed_by='x'`); err == nil {
		t.Fatal("database accepted a completed deadline with no evidence")
	}
	// ...and an edit of its date
	if err := mustExec(t, pool, `UPDATE legal_matter_deadlines SET due_date='2027-01-01'`); err == nil {
		t.Fatal("database accepted an edited deadline date")
	}
	done, err := s.CompleteDeadline(ctx, m.MatterID, d.DeadlineID, domain.CompleteDeadlineRequest{CompletedOn: "2026-01-30", EvidenceRef: "doc-77"}, a)
	if err != nil || done.EffectiveStatus != "COMPLETED" {
		t.Fatalf("complete: %v %+v", err, done)
	}
	if _, err := s.CompleteDeadline(ctx, m.MatterID, d.DeadlineID, domain.CompleteDeadlineRequest{CompletedOn: "2026-01-31", EvidenceRef: "doc-78"}, a); !errors.Is(err, domain.ErrDeadlineCompleted) {
		t.Fatalf("second completion: %v", err)
	}
	if _, err := s.CompleteDeadline(ctx, m.MatterID, "dln-missing", domain.CompleteDeadlineRequest{EvidenceRef: "x", CompletedOn: "2026-01-30"}, a); !errors.Is(err, domain.ErrDeadlineNotFound) {
		t.Fatalf("missing deadline: %v", err)
	}
	if _, err := s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "settled out of court"}, 0, a); err != nil {
		t.Fatalf("close once deadlines are done: %v", err)
	}
}

func TestMatter_CloseReopenAndClosedIsFrozen(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)

	// a hold request the caller did not know about makes the close retry
	hr, err := s.BeginHoldRequest(ctx, m.MatterID, domain.RequestHoldRequest{Reason: "r", ScopeDescription: "s", Authority: "court"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "b"}, 0, a); !errors.Is(err, domain.ErrMatterChanged) {
		t.Fatalf("close with an unchecked hold request: %v", err)
	}
	if _, err := s.FinishHoldRequest(ctx, hr.RequestID, "hold-1", "", a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishHoldRequest(ctx, hr.RequestID, "hold-2", "", a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("a finished hold request finished again: %v", err)
	}
	closed, err := s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "case dismissed"}, 1, a)
	if err != nil || closed.Status != domain.MatterClosed || closed.ClosedBy != "gc-1" {
		t.Fatalf("close: %v %+v", err, closed)
	}
	if _, err := s.AddIssue(ctx, m.MatterID, domain.AddIssueRequest{Title: "late"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("issue added to a closed matter: %v", err)
	}
	if _, err := s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "again"}, 1, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("closing twice: %v", err)
	}
	re, err := s.ReopenMatter(ctx, m.MatterID, domain.ReopenMatterRequest{Reason: "appeal filed"}, a)
	if err != nil || re.Status != domain.MatterActive || re.ReopenCount != 1 || re.ClosedAt != nil {
		t.Fatalf("reopen: %v %+v", err, re)
	}
	if _, err := s.ReopenMatter(ctx, m.MatterID, domain.ReopenMatterRequest{Reason: "x"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("reopening an open matter: %v", err)
	}
	evs, _ := s.ListMatterEvents(ctx, m.MatterID)
	var sawClose, sawReopen bool
	for _, e := range evs {
		sawClose = sawClose || e.EventType == "matter.closed"
		if e.EventType == "matter.reopened" && e.Detail["close_basis"] == "case dismissed" {
			sawReopen = true
		}
	}
	if !sawClose || !sawReopen {
		t.Fatalf("the closure being undone is not readable in the history: %+v", evs)
	}
}

func TestMatter_HoldRequestFailureAndHistoryAppendOnly(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)

	hr, _ := s.BeginHoldRequest(ctx, m.MatterID, domain.RequestHoldRequest{Reason: "r", ScopeDescription: "s", Authority: "court"}, a)
	if hr.Status != "PENDING" {
		t.Fatalf("status %s", hr.Status)
	}
	f, err := s.FinishHoldRequest(ctx, hr.RequestID, "", "registry unreachable", a)
	if err != nil || f.Status != "FAILED" || f.HoldID != "" {
		t.Fatalf("failed hold request: %v %+v", err, f)
	}
	for _, q := range []string{
		`DELETE FROM legal_matter_events`,
		`UPDATE legal_matter_events SET actor_id = 'x'`,
		`DELETE FROM legal_matters`,
		`UPDATE legal_matters SET opened_by = 'someone-else'`,
		`UPDATE legal_matter_hold_requests SET reason = 'rewritten'`,
	} {
		if err := mustExec(t, pool, q); err == nil {
			t.Errorf("database accepted: %s", q)
		}
	}
}

func TestMatter_SettlementAndPrivilegeChange(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)

	amt := 125000.5
	got, err := s.RecordSettlement(ctx, m.MatterID, domain.RecordSettlementRequest{SettlementRef: "SA-9", Amount: &amt, Currency: "USD", SettledOn: "2026-03-03"}, a)
	if err != nil || got.Status != domain.MatterSettling || got.SettlementAmount == nil || *got.SettlementAmount != amt || got.SettlementDate != "2026-03-03" {
		t.Fatalf("settlement: %v %+v", err, got)
	}
	p, err := s.ClassifyPrivilege(ctx, m.MatterID, domain.ClassifyPrivilegeRequest{PrivilegeClass: domain.PrivilegePrivileged, Reason: "counsel advice"}, a)
	if err != nil || p.PrivilegeClass != domain.PrivilegePrivileged {
		t.Fatalf("classify: %v %+v", err, p)
	}
	d, err := s.GetMatterDetail(ctx, m.MatterID, "2026-03-04")
	if err != nil || d.PrivilegeClass != domain.PrivilegePrivileged {
		t.Fatalf("detail: %v %+v", err, d)
	}
	if _, err := s.GetMatter(tenantCtx("tenant-b"), m.MatterID); !errors.Is(err, domain.ErrMatterNotFound) {
		t.Fatalf("another tenant read the matter: %v", err)
	}
}
