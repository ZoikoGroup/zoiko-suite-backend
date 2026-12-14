package store_test

import (
	"errors"
	"testing"

	"zoiko.io/retention-registry-svc/internal/domain"
	"zoiko.io/retention-registry-svc/internal/store"
)

func addTgt(t *testing.T, s *store.PgStore, tenant, hold, ref string) *domain.HoldTarget {
	t.Helper()
	tg, err := s.AddHoldTarget(ctxFor(tenant), domain.AddTargetInput{HoldID: hold, CallerTenantID: tenant, Actor: "a", TargetType: "REPOSITORY", TargetRef: ref}, "c")
	if err != nil {
		t.Fatalf("add target: %v", err)
	}
	return tg
}

func rcpt(s *store.PgStore, tenant, hold, target string, scope int) error {
	n := 3
	_, err := s.RecordTargetReceipt(ctxFor(tenant), domain.ReceiptInput{HoldID: hold, TargetID: target, CallerTenantID: tenant, Actor: "connector",
		Outcome: domain.ReceiptAck, ScopeRevision: scope, ConnectorVersion: "1.0", ProtectedVersionCount: &n}, "c")
	return err
}

func TestHoldTargets_PG_CoverageAmendAndStaleReceipt(t *testing.T) {
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin))
	id := addHold(t, s, tenantA, "PG_TGT", strp(tenantA))

	a, b := addTgt(t, s, tenantA, id, "repo-a"), addTgt(t, s, tenantA, id, "repo-b")
	if _, err := s.AddHoldTarget(ctxFor(tenantA), domain.AddTargetInput{HoldID: id, CallerTenantID: tenantA, Actor: "a", TargetType: "REPOSITORY", TargetRef: "repo-a"}, "c"); !errors.Is(err, domain.ErrTargetExists) {
		t.Fatalf("duplicate: got %v", err)
	}
	if err := rcpt(s, tenantA, id, a.TargetID, 1); err != nil {
		t.Fatalf("receipt: %v", err)
	}
	cov, err := s.ListHoldTargets(ctxFor(tenantA), id, tenantA)
	if err != nil || cov.State != domain.CoveragePartiallyApplied || cov.Acknowledged != 1 || cov.Pending != 1 || len(cov.Unresolved) != 1 {
		t.Fatalf("1 of 2: %+v %v", cov, err)
	}
	if err := rcpt(s, tenantA, id, b.TargetID, 1); err != nil {
		t.Fatal(err)
	}
	if cov, _ = s.ListHoldTargets(ctxFor(tenantA), id, tenantA); cov.State != domain.CoverageComplete {
		t.Fatalf("both acknowledged: %+v", cov)
	}

	// Amend: scope text change bumps scope_revision; a title-only change does not.
	scope := "wider scope"
	h, err := s.AmendLegalHold(ctxFor(tenantA), domain.AmendInput{ID: id, CallerTenantID: tenantA, Actor: "counsel", ExpectedRevision: 1, Reason: "more custodians", ScopeDescription: &scope}, "c")
	if err != nil || h.ScopeRevision != 2 || h.Revision != 2 || h.HoldStatus != domain.HoldStatusActive {
		t.Fatalf("amend: %+v %v", h, err)
	}
	title := "T"
	h, err = s.AmendLegalHold(ctxFor(tenantA), domain.AmendInput{ID: id, CallerTenantID: tenantA, Actor: "counsel", ExpectedRevision: 2, Reason: "rename", Title: &title}, "c")
	if err != nil || h.ScopeRevision != 2 || h.Revision != 3 {
		t.Fatalf("title-only amend must not move scope revision: %+v %v", h, err)
	}
	if cov, _ = s.ListHoldTargets(ctxFor(tenantA), id, tenantA); cov.State != domain.CoveragePartiallyApplied || cov.Stale != 2 {
		t.Fatalf("receipts for the old scope must be stale: %+v", cov)
	}
	if err := rcpt(s, tenantA, id, a.TargetID, 1); !errors.Is(err, domain.ErrReceiptStale) {
		t.Fatalf("replayed receipt: got %v", err)
	}
	if !resolveBlocked(t, s, tenantA, "PG_TGT") {
		t.Fatal("amending must not interrupt protection")
	}
	if _, err := s.AmendLegalHold(ctxFor(tenantA), domain.AmendInput{ID: id, CallerTenantID: tenantA, Actor: "c", ExpectedRevision: 1, Reason: "r", Title: &title}, "c"); !errors.Is(err, domain.ErrHoldStaleRevision) {
		t.Fatalf("stale revision: %v", err)
	}
	if _, err := s.AmendLegalHold(ctxFor(tenantA), domain.AmendInput{ID: id, CallerTenantID: tenantA, Actor: "c", ExpectedRevision: 3, Reason: "r", Title: &title}, "c"); !errors.Is(err, domain.ErrAmendNoChange) {
		t.Fatalf("no-op amend: %v", err)
	}
	evs, _ := s.ListHoldEvents(ctxFor(tenantA), id, tenantA)
	seen := map[string]bool{}
	for _, e := range evs {
		seen[e.EventType] = true
	}
	for _, want := range []string{"TARGET_ADDED", "RECEIPT_RECORDED", "AMENDED"} {
		if !seen[want] {
			t.Errorf("history is missing %s", want)
		}
	}
}

func TestHoldTargets_PG_IsolationAndTerminal(t *testing.T) {
	admin := openAdminPool(t)
	s := store.NewPgStore(appRolePool(t, admin))
	idB := addHold(t, s, tenantB, "PG_TGT_ISO", strp(tenantB))
	tgB := addTgt(t, s, tenantB, idB, "repo")
	if _, err := s.ListHoldTargets(ctxFor(tenantA), idB, tenantA); !errors.Is(err, domain.ErrLegalHoldNotFound) {
		t.Fatalf("another tenant's targets: %v", err)
	}
	if err := rcpt(s, tenantA, idB, tgB.TargetID, 1); !errors.Is(err, domain.ErrLegalHoldNotFound) {
		t.Fatalf("another tenant's receipt: %v", err)
	}
	// A target id from a different hold is not found for this hold.
	idA := addHold(t, s, tenantA, "PG_TGT_ISO2", strp(tenantA))
	if err := rcpt(s, tenantA, idA, tgB.TargetID, 1); !errors.Is(err, domain.ErrTargetNotFound) {
		t.Fatalf("foreign target id: %v", err)
	}
	// Once released, a hold takes no targets and no receipts.
	tgA := addTgt(t, s, tenantA, idA, "repo")
	if _, err := s.ReleaseLegalHold(ctxFor(tenantA), idA, tenantA, "x", "y"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := s.AddHoldTarget(ctxFor(tenantA), domain.AddTargetInput{HoldID: idA, CallerTenantID: tenantA, Actor: "a", TargetType: "R", TargetRef: "r2"}, "c"); !errors.Is(err, domain.ErrHoldWrongState) {
		t.Fatalf("target on released hold: %v", err)
	}
	if err := rcpt(s, tenantA, idA, tgA.TargetID, 1); !errors.Is(err, domain.ErrHoldWrongState) {
		t.Fatalf("receipt on released hold: %v", err)
	}
}
