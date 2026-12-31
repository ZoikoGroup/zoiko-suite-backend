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

func TestMatter_RegisterDeadlinesFollowTheAccessList(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	std := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)
	priv := openMatter(t, s, ctx, "gc-1", domain.PrivilegePrivileged)
	for _, m := range []*domain.Matter{std, priv} {
		if _, err := s.AddDeadline(ctx, m.MatterID, domain.AddDeadlineRequest{Title: "File defence " + m.MatterID, DueDate: "2026-03-10", Basis: "court order"}, a); err != nil {
			t.Fatal(err)
		}
	}
	titles := func(who string, within int) []string {
		l, err := s.ListRegisterMatterDeadlines(ctx, "le-1", who, "2026-03-01", within)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, d := range l {
			if d.MatterTitle == "" {
				t.Errorf("a register deadline carries its matter title: %+v", d)
			}
			out = append(out, d.MatterID)
		}
		return out
	}
	if got := titles("gc-1", 0); len(got) != 2 {
		t.Errorf("the opener sees both matters' deadlines, got %v", got)
	}
	if got := titles("stranger", 0); len(got) != 1 || got[0] != std.MatterID {
		t.Errorf("a stranger sees only the standard matter's deadline, got %v", got)
	}
	if got := titles("gc-1", 5); len(got) != 0 {
		t.Errorf("nothing falls due within 5 days of 2026-03-01, got %v", got)
	}
	if got := titles("gc-1", 10); len(got) != 2 {
		t.Errorf("both fall due within 10 days, got %v", got)
	}
	if other, _ := s.ListRegisterMatterDeadlines(tenantCtx("tenant-b"), "le-1", "gc-1", "2026-03-01", 0); len(other) != 0 {
		t.Errorf("tenant-b sees %d of tenant-a's deadlines", len(other))
	}
}

func TestMatter_PauseResumeKeepsTheStatusAndStopsOverdue(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)
	if _, err := s.AddDeadline(ctx, m.MatterID, domain.AddDeadlineRequest{Title: "File defence", DueDate: "2026-03-10", Basis: "order"}, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResumeMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "x"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("resuming a matter that is not paused: %v", err)
	}
	if _, err := s.AssignCounsel(ctx, m.MatterID, domain.AssignCounselRequest{Kind: "INTERNAL", DisplayName: "GC", AccessFrom: "2026-01-01"}, a); err != nil {
		t.Fatal(err)
	}
	paused, err := s.PauseMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "stay pending appeal"}, a)
	if err != nil || paused.Status != domain.MatterOnHold || paused.ResumeStatus != domain.MatterActive || paused.HeldBy != "gc-1" || paused.HoldReason == "" {
		t.Fatalf("pause: %v %+v", err, paused)
	}
	if _, err := s.PauseMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "again"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("pausing twice: %v", err)
	}
	// still editable while paused
	if _, err := s.AddIssue(ctx, m.MatterID, domain.AddIssueRequest{Title: "Jurisdiction"}, a); err != nil {
		t.Fatalf("a paused matter stays editable: %v", err)
	}
	// a settlement is recorded after resuming, not while paused
	if _, err := s.RecordSettlement(ctx, m.MatterID, domain.RecordSettlementRequest{SettlementRef: "S1", SettledOn: "2026-03-01"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("settlement on a paused matter: %v", err)
	}
	dl, _ := s.ListDeadlines(ctx, m.MatterID, "2026-04-01")
	if len(dl) != 1 || dl[0].EffectiveStatus != "ON_HOLD" || dl[0].DueDate != "2026-03-10" {
		t.Fatalf("a paused matter's open deadline is ON_HOLD, date untouched: %+v", dl)
	}
	if reg, _ := s.ListRegisterMatterDeadlines(ctx, "le-1", "gc-1", "2026-04-01", 0); len(reg) != 1 || reg[0].EffectiveStatus != "ON_HOLD" {
		t.Fatalf("register-wide: %+v", reg)
	}
	if d, _ := s.GetMatterDetail(ctx, m.MatterID, "2026-04-01"); d.OverdueDeadlines != 0 || d.OpenDeadlines != 1 {
		t.Fatalf("overdue count on a paused matter: %+v", d)
	}
	resumed, err := s.ResumeMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "appeal decided"}, a)
	if err != nil || resumed.Status != domain.MatterActive || resumed.HeldAt != nil || resumed.ResumeStatus != "" {
		t.Fatalf("resume goes back to the status it was paused from: %v %+v", err, resumed)
	}
	if dl, _ := s.ListDeadlines(ctx, m.MatterID, "2026-04-01"); dl[0].EffectiveStatus != "OVERDUE" {
		t.Fatalf("after resuming the deadline counts as overdue again: %+v", dl)
	}
	evs, _ := s.ListMatterEvents(ctx, m.MatterID)
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.EventType)
	}
	if !strings.Contains(strings.Join(kinds, ","), "matter.paused") || !strings.Contains(strings.Join(kinds, ","), "matter.resumed") {
		t.Errorf("pause and resume are in the history: %v", kinds)
	}
}

func TestMatter_CloseFromPausedAndArchiveIsReadOnly(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)
	if _, err := s.ArchiveMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "x"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("only a closed matter can be archived: %v", err)
	}
	if _, err := s.PauseMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "standstill"}, a); err != nil {
		t.Fatal(err)
	}
	closed, err := s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "withdrawn"}, 0, a)
	if err != nil || closed.Status != domain.MatterClosed || closed.HeldAt != nil || closed.ResumeStatus != "" {
		t.Fatalf("a paused matter closes when the usual checks pass, and the pause is cleared: %v %+v", err, closed)
	}
	arch, err := s.ArchiveMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "file put away"}, a)
	if err != nil || arch.Status != domain.MatterArchived || arch.ArchivedBy != "gc-1" || arch.CloseBasis == "" {
		t.Fatalf("archive: %v %+v", err, arch)
	}
	if _, err := s.ReopenMatter(ctx, m.MatterID, domain.ReopenMatterRequest{Reason: "x"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("an archived matter cannot be reopened directly: %v", err)
	}
	if _, err := s.AddIssue(ctx, m.MatterID, domain.AddIssueRequest{Title: "late"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("an archived matter is read-only: %v", err)
	}
	if _, err := s.GrantMatterAccess(ctx, m.MatterID, domain.GrantAccessRequest{PrincipalID: "p", Role: domain.AccessView, AccessFrom: "2026-01-01", Reason: "r"}, "2026-06-01", a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("no new access on an archived matter: %v", err)
	}
	if err := mustExec(t, pool, `UPDATE legal_matters SET status = 'ACTIVE' WHERE status = 'ARCHIVED'`); err == nil {
		t.Error("database accepted moving an archived matter anywhere but CLOSED")
	}
	// default list hides it; an explicit status shows it
	def, _ := s.ListMatters(ctx, "le-1", "", "gc-1", "2026-06-01", 50, 0)
	arc, _ := s.ListMatters(ctx, "le-1", "ARCHIVED", "gc-1", "2026-06-01", 50, 0)
	if len(def) != 0 || len(arc) != 1 {
		t.Fatalf("default list %d (want 0), ARCHIVED list %d (want 1)", len(def), len(arc))
	}
	back, err := s.UnarchiveMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "needed again"}, a)
	if err != nil || back.Status != domain.MatterClosed || back.ArchivedAt != nil {
		t.Fatalf("unarchive: %v %+v", err, back)
	}
	if _, err := s.ReopenMatter(ctx, m.MatterID, domain.ReopenMatterRequest{Reason: "new facts"}, a); err != nil {
		t.Fatalf("after unarchiving the matter can be reopened: %v", err)
	}
}

func TestMatter_AccessGrantsLetPeopleInAndRevokingTakesThemOut(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	priv := openMatter(t, s, ctx, "gc-1", domain.PrivilegePrivileged)
	if _, err := s.AddDeadline(ctx, priv.MatterID, domain.AddDeadlineRequest{Title: "File", DueDate: "2026-07-01", Basis: "order"}, a); err != nil {
		t.Fatal(err)
	}
	sees := func(who string) (matters, deadlines int) {
		ms, _ := s.ListMatters(ctx, "le-1", "", who, "2026-06-01", 50, 0)
		ds, _ := s.ListRegisterMatterDeadlines(ctx, "le-1", who, "2026-06-01", 0)
		return len(ms), len(ds)
	}
	if m, d := sees("auditor"); m != 0 || d != 0 {
		t.Fatalf("before a grant the auditor sees %d matters and %d deadlines", m, d)
	}
	g, err := s.GrantMatterAccess(ctx, priv.MatterID, domain.GrantAccessRequest{PrincipalID: "auditor", Role: domain.AccessView, AccessFrom: "2026-05-01", AccessUntil: "2026-12-31", Reason: "annual audit"}, "2026-06-01", a)
	if err != nil || g.EffectiveStatus != "ACTIVE" || g.GrantedBy != "gc-1" {
		t.Fatalf("grant: %v %+v", err, g)
	}
	if m, d := sees("auditor"); m != 1 || d != 1 {
		t.Fatalf("with a grant the auditor sees %d matters and %d deadlines, want 1 and 1", m, d)
	}
	if m, _ := sees("stranger"); m != 0 {
		t.Fatalf("someone else's grant opens nothing for a stranger: %d", m)
	}
	grants, _ := s.ListMatterAccess(ctx, priv.MatterID, "2026-06-01")
	if len(grants) != 1 || grants[0].Role != domain.AccessView {
		t.Fatalf("list: %+v", grants)
	}
	rev, err := s.RevokeMatterAccess(ctx, priv.MatterID, g.AccessID, domain.ReasonRequest{Reason: "audit finished"}, "2026-06-02", a)
	if err != nil || rev.EffectiveStatus != "REVOKED" || rev.RevokedBy != "gc-1" {
		t.Fatalf("revoke: %v %+v", err, rev)
	}
	if m, d := sees("auditor"); m != 0 || d != 0 {
		t.Fatalf("after revoking the auditor sees %d matters and %d deadlines", m, d)
	}
	if _, err := s.RevokeMatterAccess(ctx, priv.MatterID, g.AccessID, domain.ReasonRequest{Reason: "again"}, "2026-06-02", a); !errors.Is(err, domain.ErrMatterAccessRevoked) {
		t.Fatalf("revoking twice: %v", err)
	}
	if _, err := s.RevokeMatterAccess(ctx, priv.MatterID, "acc-nope", domain.ReasonRequest{Reason: "x"}, "2026-06-02", a); !errors.Is(err, domain.ErrMatterAccessNotFound) {
		t.Fatalf("unknown grant: %v", err)
	}
	for name, q := range map[string]string{
		"edit a role": `UPDATE legal_matter_access SET role = 'EDIT'`,
		"delete":      `DELETE FROM legal_matter_access`,
		"unrevoke":    `UPDATE legal_matter_access SET revoked_at = NULL, revoked_by = NULL, revoke_reason = NULL`,
	} {
		if err := mustExec(t, pool, q); err == nil {
			t.Errorf("database accepted: %s", name)
		}
	}
	// a grant that has ended on its own stops working without anyone revoking it
	if _, err := s.GrantMatterAccess(ctx, priv.MatterID, domain.GrantAccessRequest{PrincipalID: "temp", Role: domain.AccessEdit, AccessFrom: "2026-01-01", AccessUntil: "2026-03-01", Reason: "short job"}, "2026-06-01", a); err != nil {
		t.Fatal(err)
	}
	if m, _ := sees("temp"); m != 0 {
		t.Fatalf("an expired grant still lets someone in: %d", m)
	}
	if other, _ := s.ListMatterAccess(tenantCtx("tenant-b"), priv.MatterID, "2026-06-01"); len(other) != 0 {
		t.Fatalf("tenant-b sees %d of tenant-a's grants", len(other))
	}
}

func TestMatter_ArchivedIsReadOnlyInTheServiceAndTheDatabase(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegePrivileged)
	dl, err := s.AddDeadline(ctx, m.MatterID, domain.AddDeadlineRequest{Title: "File", DueDate: "2026-07-01", Basis: "order"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteDeadline(ctx, m.MatterID, dl.DeadlineID, domain.CompleteDeadlineRequest{CompletedOn: "2026-06-01", EvidenceRef: "doc-1"}, a); err != nil {
		t.Fatal(err)
	}
	grant, err := s.GrantMatterAccess(ctx, m.MatterID, domain.GrantAccessRequest{PrincipalID: "auditor", Role: domain.AccessView, AccessFrom: "2026-01-01", Reason: "audit"}, "2026-06-01", a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "settled"}, 0, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ArchiveMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "put away"}, a); err != nil {
		t.Fatal(err)
	}

	refused := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, domain.ErrMatterWrongStatus) {
			t.Errorf("%s on an archived matter: got %v, want ErrMatterWrongStatus", name, err)
		}
	}
	_, err = s.AssignCounsel(ctx, m.MatterID, domain.AssignCounselRequest{Kind: "INTERNAL", DisplayName: "x", AccessFrom: "2026-01-01"}, a)
	refused("assign counsel", err)
	_, err = s.AddIssue(ctx, m.MatterID, domain.AddIssueRequest{Title: "x"}, a)
	refused("add issue", err)
	_, err = s.AddDeadline(ctx, m.MatterID, domain.AddDeadlineRequest{Title: "x", DueDate: "2027-01-01", Basis: "b"}, a)
	refused("add deadline", err)
	_, err = s.CompleteDeadline(ctx, m.MatterID, dl.DeadlineID, domain.CompleteDeadlineRequest{CompletedOn: "2026-06-02", EvidenceRef: "doc-2"}, a)
	refused("complete deadline", err)
	_, err = s.AddEvidence(ctx, m.MatterID, domain.AddEvidenceRequest{DocumentRef: "doc-3"}, a)
	refused("add evidence", err)
	_, err = s.BeginHoldRequest(ctx, m.MatterID, domain.RequestHoldRequest{Reason: "r", ScopeDescription: "all", Authority: "GC"}, a)
	refused("request hold", err)
	_, err = s.RecordSettlement(ctx, m.MatterID, domain.RecordSettlementRequest{SettlementRef: "S", SettledOn: "2026-06-01"}, a)
	refused("record settlement", err)
	_, err = s.ClassifyPrivilege(ctx, m.MatterID, domain.ClassifyPrivilegeRequest{PrivilegeClass: domain.PrivilegeStandard, Reason: "x"}, a)
	refused("change privilege", err)
	_, err = s.GrantMatterAccess(ctx, m.MatterID, domain.GrantAccessRequest{PrincipalID: "p", Role: domain.AccessView, AccessFrom: "2026-01-01", Reason: "r"}, "2026-06-01", a)
	refused("grant access", err)
	_, err = s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "again"}, 0, a)
	refused("close", err)
	_, err = s.ReopenMatter(ctx, m.MatterID, domain.ReopenMatterRequest{Reason: "x"}, a)
	refused("reopen", err)
	_, err = s.PauseMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "x"}, a)
	refused("pause", err)

	// The database refuses the same writes if the service were bypassed, each time with the archived-matter reason.
	for name, q := range map[string]string{
		"counsel":      `INSERT INTO legal_matter_counsel (counsel_id, tenant_id, matter_id, kind, display_name, access_from, assigned_by) VALUES ('csl-x','tenant-a','` + m.MatterID + `','INTERNAL','x','2026-01-01','u')`,
		"issue":        `INSERT INTO legal_matter_issues (issue_id, tenant_id, matter_id, title, created_by) VALUES ('iss-x','tenant-a','` + m.MatterID + `','x','u')`,
		"deadline":     `INSERT INTO legal_matter_deadlines (deadline_id, tenant_id, matter_id, title, due_date, basis, created_by) VALUES ('dl-x','tenant-a','` + m.MatterID + `','x','2027-01-01','b','u')`,
		"evidence":     `INSERT INTO legal_matter_evidence (evidence_id, tenant_id, matter_id, document_ref, added_by) VALUES ('ev-x','tenant-a','` + m.MatterID + `','d','u')`,
		"hold request": `INSERT INTO legal_matter_hold_requests (request_id, tenant_id, matter_id, reason, scope_description, authority, requested_by) VALUES ('hr-x','tenant-a','` + m.MatterID + `','r','s','a','u')`,
		"access grant": `INSERT INTO legal_matter_access (access_id, tenant_id, matter_id, principal_id, role, access_from, reason, granted_by) VALUES ('ac-x','tenant-a','` + m.MatterID + `','p','VIEW','2026-01-01','r','u')`,
	} {
		err := mustExec(t, pool, q)
		if err == nil || !strings.Contains(err.Error(), "archived matter") {
			t.Errorf("database insert of a %s on an archived matter: %v", name, err)
		}
	}
	// A matter that is not archived still takes the same insert, so the refusals above are the guard and not a typo.
	other := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)
	if err := mustExec(t, pool, `INSERT INTO legal_matter_issues (issue_id, tenant_id, matter_id, title, created_by) VALUES ('iss-ok','tenant-a','`+other.MatterID+`','x','u')`); err != nil {
		t.Fatalf("the same insert on a live matter must work: %v", err)
	}

	// The two deliberate exceptions: taking access away, and the history of archiving itself.
	if rev, err := s.RevokeMatterAccess(ctx, m.MatterID, grant.AccessID, domain.ReasonRequest{Reason: "audit finished"}, "2026-06-02", a); err != nil || rev.EffectiveStatus != "REVOKED" {
		t.Fatalf("revoking access on an archived matter must work: %v %+v", err, rev)
	}
	if _, err := s.UnarchiveMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "needed again"}, a); err != nil {
		t.Fatalf("unarchive: %v", err)
	}
	if _, err := s.AddIssue(ctx, m.MatterID, domain.AddIssueRequest{Title: "x"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("a CLOSED matter still takes no new work: %v", err)
	}
	if _, err := s.BeginHoldRequest(ctx, m.MatterID, domain.RequestHoldRequest{Reason: "new dispute", ScopeDescription: "all", Authority: "GC"}, a); err != nil {
		t.Fatalf("a hold on a closed, unarchived matter is still allowed: %v", err)
	}
}

func TestMatter_IntakeIsAcceptedOrDeclinedAndNothingElseMovesIt(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	newIntake := func() *domain.Matter {
		m := &domain.Matter{LegalEntityID: "le-1", MatterType: domain.MatterType("COMMERCIAL"), Title: "Vendor dispute", PrivilegeClass: domain.PrivilegeStandard, Status: domain.MatterIntake}
		if err := s.OpenMatter(ctx, m, a); err != nil {
			t.Fatalf("open as intake: %v", err)
		}
		if m.Status != domain.MatterIntake {
			t.Fatalf("opened as %s, want INTAKE", m.Status)
		}
		return m
	}
	m := newIntake()
	if _, err := s.AddIssue(ctx, m.MatterID, domain.AddIssueRequest{Title: "Scope of the claim"}, a); err != nil {
		t.Fatalf("an intake matter takes issues: %v", err)
	}
	if _, err := s.AssignCounsel(ctx, m.MatterID, domain.AssignCounselRequest{Kind: "INTERNAL", DisplayName: "GC", AccessFrom: "2026-01-01"}, a); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMatter(ctx, m.MatterID); got.Status != domain.MatterIntake {
		t.Fatalf("assigning counsel took an intake matter to %s; it must stay INTAKE until accepted", got.Status)
	}
	if _, err := s.PauseMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "r"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Errorf("pausing an intake matter: %v", err)
	}
	if _, err := s.RecordSettlement(ctx, m.MatterID, domain.RecordSettlementRequest{SettlementRef: "s", SettledOn: "2026-02-01"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Errorf("settling an intake matter: %v", err)
	}
	if _, err := s.CloseMatter(ctx, m.MatterID, domain.CloseMatterRequest{CloseBasis: "x"}, 0, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Errorf("closing an intake matter directly: %v", err)
	}
	accepted, err := s.AcceptIntake(ctx, m.MatterID, domain.ReasonRequest{Reason: "in scope for legal"}, a)
	if err != nil || accepted.Status != domain.MatterOpen {
		t.Fatalf("accept: %v %+v", err, accepted)
	}
	if _, err := s.AcceptIntake(ctx, m.MatterID, domain.ReasonRequest{Reason: "again"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Errorf("accepting twice: %v", err)
	}
	if _, err := s.DeclineIntake(ctx, m.MatterID, domain.ReasonRequest{Reason: "late"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Errorf("declining an accepted matter: %v", err)
	}

	d := newIntake()
	declined, err := s.DeclineIntake(ctx, d.MatterID, domain.ReasonRequest{Reason: "not a legal matter"}, a)
	if err != nil || declined.Status != domain.MatterClosed || !strings.Contains(declined.CloseBasis, "not a legal matter") {
		t.Fatalf("decline: %v %+v", err, declined)
	}
	events, err := s.ListMatterEvents(ctx, d.MatterID)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.EventType)
	}
	if got := strings.Join(kinds, ","); got != "matter.opened,matter.intake_declined" {
		t.Errorf("history %q", got)
	}
}
