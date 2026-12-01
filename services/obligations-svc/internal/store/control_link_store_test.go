package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/store"
)

func strPtr(s string) *string { return &s }

// 000018: title, description and owner round-trip through create, list and
// PATCH; a replay that names a different title is a conflict, one that
// omits it still matches; the owner filter narrows the register. Runs as the
// NOBYPASSRLS runtime-shaped role.
func TestPgStore_000018_TitleDescriptionOwner(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(rlsPool(t, admin), zap.NewNop())
	ctx := tenantCtx(testTenantID)

	p := validParams()
	p.Title, p.Description, p.OwnerPrincipalID = "  Vendor security assessment ", "Annual review", "77777777-7777-7777-7777-777777777777"
	o, created, err := s.CreateObligation(ctx, p)
	if err != nil || !created {
		t.Fatalf("create: %v created=%v", err, created)
	}
	if o.Title == nil || *o.Title != "Vendor security assessment" || o.Description == nil || *o.Description != "Annual review" ||
		o.OwnerPrincipalID == nil || *o.OwnerPrincipalID != "77777777-7777-7777-7777-777777777777" {
		t.Fatalf("stored %v %v %v", o.Title, o.Description, o.OwnerPrincipalID)
	}

	// A replay that omits the 000018 fields matches; one that changes the title is 409.
	legacy := validParams()
	if _, created, err := s.CreateObligation(ctx, legacy); err != nil || created {
		t.Fatalf("legacy replay: %v created=%v", err, created)
	}
	other := p
	other.Title = "Something else"
	if _, _, err := s.CreateObligation(ctx, other); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("different title replay: %v, want ErrConflict", err)
	}

	// A legacy obligation (no title) reads with nulls.
	q := validParams()
	q.ObligationCode = "OBL-2026-002"
	q.LegalEntityID = p.LegalEntityID
	o2, _, err := s.CreateObligation(ctx, q)
	if err != nil || o2.Title != nil || o2.OwnerPrincipalID != nil {
		t.Fatalf("legacy row: %v title=%v owner=%v", err, o2.Title, o2.OwnerPrincipalID)
	}

	mine, err := s.ListObligations(ctx, domain.ListObligationsFilter{LegalEntityID: p.LegalEntityID, OwnerPrincipalID: "77777777-7777-7777-7777-777777777777"})
	if err != nil || len(mine) != 1 || mine[0].ObligationID != o.ObligationID {
		t.Fatalf("owner filter: %v %d", err, len(mine))
	}

	// PATCH: change title and owner, clear description; version moves once.
	up, changed, err := s.UpdateObligation(ctx, domain.UpdateObligationParams{ObligationID: o.ObligationID, ExpectedVersion: o.Version,
		Title: strPtr("Vendor security assessment 2027"), Description: strPtr(""), OwnerPrincipalID: strPtr("55555555-5555-5555-5555-555555555555"),
		ActorPrincipalID: "admin-1", CorrelationID: "c-1"})
	if err != nil || !changed {
		t.Fatalf("update: %v changed=%v", err, changed)
	}
	if *up.Title != "Vendor security assessment 2027" || up.Description != nil || *up.OwnerPrincipalID != "55555555-5555-5555-5555-555555555555" || up.Version != o.Version+1 {
		t.Fatalf("updated %v %v %v v%d", *up.Title, up.Description, *up.OwnerPrincipalID, up.Version)
	}
	// The same values again change nothing.
	same, changed, err := s.UpdateObligation(ctx, domain.UpdateObligationParams{ObligationID: o.ObligationID, ExpectedVersion: up.Version,
		Title: strPtr("Vendor security assessment 2027"), ActorPrincipalID: "admin-1"})
	if err != nil || changed || same.Version != up.Version {
		t.Fatalf("no-op update: %v changed=%v v%d", err, changed, same.Version)
	}

	// The edit was announced as obligation.updated naming the fields.
	var fields string
	if err := admin.QueryRow(context.Background(), `SELECT event_payload->'payload'->>'changed_fields' FROM event_outbox
		WHERE event_type = 'obligation.updated' ORDER BY created_at DESC LIMIT 1`).Scan(&fields); err != nil {
		t.Fatal(err)
	}
	if fields != `["title", "description", "owner_principal_id"]` {
		t.Fatalf("changed_fields %s", fields)
	}

	// A blank title cannot reach the table (CHECK).
	if _, err := admin.Exec(context.Background(), `UPDATE obligations SET title = '  ' WHERE obligation_id = $1`, o.ObligationID); err == nil {
		t.Fatal("blank title accepted by the table")
	}
}

// Control links: one live link per control, ended once with a reason, never
// deleted or edited, invisible to another tenant, and each change is an
// obligation.updated with control_links in changed_fields.
func TestPgStore_000018_ControlLinks(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(rlsPool(t, admin), zap.NewNop())
	ctx := tenantCtx(testTenantID)

	o, _, err := s.CreateObligation(ctx, validParams())
	if err != nil {
		t.Fatal(err)
	}
	link, err := s.LinkControl(ctx, domain.LinkControlParams{ObligationID: o.ObligationID, ControlRef: "CS-07",
		ControlTitle: "Vendor security review", ActorPrincipalID: "admin-1", CorrelationID: "c-1"})
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	if link.ControlRef != "CS-07" || link.ControlTitle == nil || *link.ControlTitle != "Vendor security review" || link.EndedAt != nil {
		t.Fatalf("link %+v", link)
	}
	if _, err := s.LinkControl(ctx, domain.LinkControlParams{ObligationID: o.ObligationID, ControlRef: "CS-07", ActorPrincipalID: "admin-1"}); !errors.Is(err, domain.ErrControlLinkExists) {
		t.Fatalf("second live link: %v, want ErrControlLinkExists", err)
	}
	if _, err := s.LinkControl(ctx, domain.LinkControlParams{ObligationID: "11111111-1111-1111-1111-111111111111", ControlRef: "CS-07", ActorPrincipalID: "admin-1"}); !errors.Is(err, domain.ErrObligationNotFound) {
		t.Fatalf("unknown obligation: %v", err)
	}

	// Another tenant sees neither the obligation nor the link.
	if _, err := s.ListControlLinks(tenantCtx(otherTenantID), o.ObligationID, false); !errors.Is(err, domain.ErrObligationNotFound) {
		t.Fatalf("other tenant list: %v", err)
	}
	if _, err := s.EndControlLink(tenantCtx(otherTenantID), domain.EndControlLinkParams{ObligationID: o.ObligationID, LinkID: link.LinkID,
		Reason: "x", ActorPrincipalID: "intruder"}); !errors.Is(err, domain.ErrObligationNotFound) {
		t.Fatalf("other tenant end: %v", err)
	}

	ended, err := s.EndControlLink(ctx, domain.EndControlLinkParams{ObligationID: o.ObligationID, LinkID: link.LinkID,
		Reason: "control retired", ActorPrincipalID: "admin-1", CorrelationID: "c-2"})
	if err != nil || ended.EndedAt == nil || *ended.EndReason != "control retired" || *ended.EndedBy != "admin-1" {
		t.Fatalf("end: %v %+v", err, ended)
	}
	if _, err := s.EndControlLink(ctx, domain.EndControlLinkParams{ObligationID: o.ObligationID, LinkID: link.LinkID,
		Reason: "again", ActorPrincipalID: "admin-1"}); !errors.Is(err, domain.ErrControlLinkEnded) {
		t.Fatalf("end twice: %v", err)
	}
	if _, err := s.EndControlLink(ctx, domain.EndControlLinkParams{ObligationID: o.ObligationID, LinkID: "22222222-2222-2222-2222-222222222222",
		Reason: "x", ActorPrincipalID: "admin-1"}); !errors.Is(err, domain.ErrControlLinkNotFound) {
		t.Fatalf("unknown link: %v", err)
	}

	// After ending, the control may be linked again; history keeps both.
	if _, err := s.LinkControl(ctx, domain.LinkControlParams{ObligationID: o.ObligationID, ControlRef: "CS-07", ActorPrincipalID: "admin-1"}); err != nil {
		t.Fatalf("relink: %v", err)
	}
	all, err := s.ListControlLinks(ctx, o.ObligationID, false)
	if err != nil || len(all) != 2 {
		t.Fatalf("history: %v %d", err, len(all))
	}
	live, err := s.ListControlLinks(ctx, o.ObligationID, true)
	if err != nil || len(live) != 1 || live[0].EndedAt != nil {
		t.Fatalf("live: %v %d", err, len(live))
	}

	// The table refuses delete and any edit, even from the owner.
	bg := context.Background()
	if _, err := admin.Exec(bg, `DELETE FROM obligation_control_links WHERE link_id = $1`, link.LinkID); err == nil {
		t.Fatal("delete of a link succeeded")
	}
	if _, err := admin.Exec(bg, `UPDATE obligation_control_links SET end_reason = 'rewritten' WHERE link_id = $1`, link.LinkID); err == nil {
		t.Fatal("an ended link was edited")
	}
	if _, err := admin.Exec(bg, `UPDATE obligation_control_links SET control_ref = 'OTHER' WHERE link_id = $1`, live[0].LinkID); err == nil {
		t.Fatal("a live link's control_ref was edited")
	}

	// Each change was announced as obligation.updated (control_links).
	var n int
	if err := admin.QueryRow(bg, `SELECT count(*) FROM event_outbox WHERE event_type = 'obligation.updated'
		AND event_payload->'payload'->'changed_fields' ? 'control_links'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("control_links events %d, want 3 (link, end, relink)", n)
	}

	// A CLOSED obligation takes no new link.
	if _, _, err := s.UpdateObligationStatus(ctx, o.ObligationID, "CLOSED", 0, "admin-1", "c-3"); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := s.LinkControl(ctx, domain.LinkControlParams{ObligationID: o.ObligationID, ControlRef: "VM-02", ActorPrincipalID: "admin-1"}); !errors.Is(err, domain.ErrObligationClosed) {
		t.Fatalf("link on CLOSED: %v", err)
	}
}

// The entity clock list returns only that entity's clocks.
func TestPgStore_000018_ListClocksByEntity(t *testing.T) {
	e := newClockEnv(t)
	due := time.Date(2027, 1, 7, 23, 59, 59, 0, time.UTC)
	e.start(t, "entity-a", due, domain.ClockClassHardLegal)

	// A second obligation on another entity with its own clock.
	other := validParams()
	other.ObligationCode, other.LegalEntityID = "OBL-OTHER-ENTITY", "00000000-0000-0000-0000-0000000000ee"
	o2, _, err := e.s.CreateObligation(e.ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	first := e.obl
	e.obl = o2
	e.start(t, "entity-b", due, domain.ClockClassHardLegal)

	got, err := e.s.ListClocks(e.ctx, domain.ListClocksFilter{LegalEntityID: first.LegalEntityID, Limit: 50})
	if err != nil || len(got) != 1 || got[0].LegalEntityID != first.LegalEntityID || got[0].ObligationID != first.ObligationID {
		t.Fatalf("entity clocks: %v %d", err, len(got))
	}
	// Another tenant reads none of them.
	none, err := e.s.ListClocks(tenantCtx(otherTenantID), domain.ListClocksFilter{LegalEntityID: first.LegalEntityID, Limit: 50})
	if err != nil || len(none) != 0 {
		t.Fatalf("other tenant: %v %d", err, len(none))
	}
}

// The summary counts obligations per legal entity of the caller's tenant only.
func TestPgStore_Summary_CountsPerEntity(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	s := store.New(rlsPool(t, admin), zap.NewNop())
	ctx := tenantCtx(testTenantID)
	a := validParams()
	b := validParams()
	b.ObligationCode, b.LegalEntityID = "OBL-B", "00000000-0000-0000-0000-0000000000bb"
	c := validParams()
	c.ObligationCode = "OBL-C"
	for _, p := range []domain.CreateObligationParams{a, b, c} {
		if _, _, err := s.CreateObligation(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	other := validParams()
	other.ObligationCode = "OBL-OTHER-TENANT"
	if _, _, err := s.CreateObligation(tenantCtx(otherTenantID), other); err != nil {
		t.Fatal(err)
	}
	sum, err := s.Summary(ctx, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.ObligationsByEntity) != 2 || sum.ObligationsByEntity[a.LegalEntityID] != 2 || sum.ObligationsByEntity[b.LegalEntityID] != 1 {
		t.Fatalf("by entity %v", sum.ObligationsByEntity)
	}
}

// 000018 applies, rolls back and re-applies on a database holding data.
func TestMigration000018_UpDownUp(t *testing.T) {
	admin := getTestPool(t)
	defer admin.Close()
	setupTestDB(t, admin)
	ctx := context.Background()
	s := store.New(admin, zap.NewNop())
	p := validParams()
	p.Title = "Kept across up/down/up? no: title goes with the column"
	if _, _, err := s.CreateObligation(tenantCtx(testTenantID), p); err != nil {
		t.Fatal(err)
	}
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "..", "..", "deployments", "migrations")
	run := func(name string) {
		t.Helper()
		sql, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	run("000018_title_owner_control_links.down.sql")
	var cols int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'obligations'
		AND column_name IN ('title', 'description', 'owner_principal_id')`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("down left %d columns (%v)", cols, err)
	}
	var tbl *string
	_ = admin.QueryRow(ctx, `SELECT to_regclass('obligation_control_links')::text`).Scan(&tbl)
	if tbl != nil {
		t.Fatal("down left obligation_control_links")
	}
	// 000016's shared delete guard must survive 000018's down.
	var fn int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname = 'obligations_refuse_delete'`).Scan(&fn); err != nil || fn != 1 {
		t.Fatalf("obligations_refuse_delete gone after down (%d, %v)", fn, err)
	}
	run("000018_title_owner_control_links.up.sql")
	run("000018_title_owner_control_links.up.sql") // idempotent re-apply
	var n int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM obligations WHERE title IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("existing row after up: %d (%v)", n, err)
	}
}
