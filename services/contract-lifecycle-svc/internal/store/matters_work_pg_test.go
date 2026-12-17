package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool).
func TestMatterWork_HistoryGuardsAndEvents(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := store.Audit{ActorID: "gc-1"}
	m := openMatter(t, s, ctx, "gc-1", domain.PrivilegeStandard)

	p, err := s.AddMatterParty(ctx, m.MatterID, domain.AddMatterPartyRequest{PartyType: "ORGANISATION", Role: "COUNTERPARTY", DisplayName: "Acme"}, a)
	if err != nil || p.IdentityVerification != "UNVERIFIED" {
		t.Fatalf("add party: %+v %v", p, err)
	}
	end := domain.EndMatterPartyRequest{EndedOn: "2026-01-02", Reason: "left the case"}
	if _, err := s.EndMatterParty(ctx, m.MatterID, p.PartyID, end, a); err != nil {
		t.Fatalf("end party: %v", err)
	}
	if _, err := s.EndMatterParty(ctx, m.MatterID, p.PartyID, end, a); !errors.Is(err, domain.ErrMatterPartyEnded) {
		t.Fatalf("ending twice: %v", err)
	}

	w, err := s.AddWorkstream(ctx, m.MatterID, domain.AddWorkstreamRequest{Title: "SECRET-TITLE", Strategy: "SECRET-PLAN", OwnerPrincipalID: "gc-1"}, a)
	if err != nil || w.Status != domain.WorkstreamPlanned || len(w.History) != 1 {
		t.Fatalf("add workstream: %+v %v", w, err)
	}
	if _, err := s.ChangeWorkstreamStatus(ctx, m.MatterID, w.WorkstreamID, domain.WorkstreamStatusRequest{Status: "COMPLETED", Reason: "r"}, a); !errors.Is(err, domain.ErrWorkstreamStep) {
		t.Fatalf("completing a planned workstream: %v", err)
	}
	if _, err := s.ChangeWorkstreamStatus(ctx, m.MatterID, w.WorkstreamID, domain.WorkstreamStatusRequest{Status: "ACTIVE", Reason: "SECRET-REASON"}, a); err != nil {
		t.Fatalf("start: %v", err)
	}
	w, err = s.AddWorkstreamNote(ctx, m.MatterID, w.WorkstreamID, domain.WorkstreamNoteRequest{Body: "SECRET-NOTE"}, a)
	if err != nil || len(w.Notes) != 1 || len(w.History) != 2 || w.Status != domain.WorkstreamActive {
		t.Fatalf("note: %+v %v", w, err)
	}

	l, err := s.AddSpendLink(ctx, m.MatterID, domain.AddSpendLinkRequest{Kind: "PURCHASE_ORDER", Reference: "PO-1", Amount: "120.50", Currency: "GBP"}, a)
	if err != nil || l.Verification != "NOT_CHECKED" || l.Amount != "120.50" {
		t.Fatalf("spend: %+v %v", l, err)
	}

	// Neither the matter history nor the outbox carries strategy content.
	var leaked int
	if err := pool.QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND payload::text LIKE '%SECRET%') +
		(SELECT count(*) FROM legal_matter_events WHERE matter_id = $1 AND detail::text LIKE '%SECRET%')`, m.MatterID).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("strategy content in events: %d %v", leaked, err)
	}

	// A table owner is subject to the triggers too.
	for _, sql := range []string{
		"UPDATE legal_matter_parties SET display_name = 'x'",
		"UPDATE legal_matter_spend_links SET amount = 1",
		"UPDATE legal_matter_workstreams SET strategy = 'x'",
		"UPDATE legal_matter_workstream_notes SET body = 'x'",
		"UPDATE legal_matter_workstream_history SET reason = 'x'",
		"DELETE FROM legal_matter_parties",
		"DELETE FROM legal_matter_workstream_notes",
	} {
		if err := mustExec(t, pool, sql); err == nil {
			t.Errorf("%s was allowed", sql)
		}
	}

	// Unfinished workstreams block closing only when configured to.
	strict := store.WithCloseBlockers(ctx, domain.CloseBlockers{Workstreams: true})
	req := domain.CloseMatterRequest{CloseBasis: "done"}
	if _, err := s.CloseMatter(strict, m.MatterID, req, 0, a); !errors.Is(err, domain.ErrMatterCloseBlocked) || !strings.Contains(err.Error(), "workstream") {
		t.Fatalf("close with an active workstream: %v", err)
	}
	if _, err := s.CloseMatter(ctx, m.MatterID, req, 0, a); err != nil {
		t.Fatalf("default close: %v", err)
	}
	if _, err := s.AddSpendLink(ctx, m.MatterID, domain.AddSpendLinkRequest{Kind: "BUDGET", Reference: "B", Amount: "1.00", Currency: "GBP"}, a); !errors.Is(err, domain.ErrMatterWrongStatus) {
		t.Fatalf("adding to a closed matter: %v", err)
	}
	if _, err := s.ArchiveMatter(ctx, m.MatterID, domain.ReasonRequest{Reason: "r"}, a); err != nil {
		t.Fatal(err)
	}
	if err := mustExec(t, pool, `INSERT INTO legal_matter_workstream_notes (note_id, tenant_id, matter_id, workstream_id, body, added_by)
		VALUES ('n-x','tenant-a','`+m.MatterID+`','`+w.WorkstreamID+`','x','u')`); err == nil {
		t.Error("a note was added to an archived matter")
	}
	if got, err := s.ListWorkstreams(tenantCtx("tenant-b"), m.MatterID); err != nil || len(got) != 0 {
		t.Errorf("tenant-b reads %d workstreams (%v)", len(got), err)
	}
}
