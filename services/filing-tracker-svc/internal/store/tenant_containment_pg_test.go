package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zoiko.io/filing-tracker-svc/internal/containment"
)

// L21 tenant-wide emergency containment, against a real PostgreSQL (TEST_DATABASE_URL). The connection is a superuser, so
// row-level security is proven separately (rls_nonsuperuser_test.go); the CHECKs, triggers and unique index are proven here,
// both through the store and by bypassing it with raw SQL.

func tproposeReq(tenant string) containment.TenantProposeRequest {
	return containment.TenantProposeRequest{IncidentRef: "INC-2026-0042", Purpose: "systemic incident across the tenant",
		ConfirmTenantID: tenant, ExpiresAt: time.Now().Add(24 * time.Hour)}
}

func tpropose(t *testing.T, s *containment.Store, tenant string) *containment.TenantSwitch {
	t.Helper()
	sw, err := s.TenantPropose(ctxTenant(tenant), tproposeReq(tenant), ctActor("req-1"))
	if err != nil {
		t.Fatalf("tenant propose: %v", err)
	}
	return sw
}

func tengage(t *testing.T, s *containment.Store, tenant string) *containment.TenantSwitch {
	t.Helper()
	sw := tpropose(t, s, tenant)
	out, err := s.TenantApprove(ctxTenant(tenant), sw.TenantSwitchID, sw.RowVersion, tenant, ctActor("appr-1"))
	if err != nil {
		t.Fatalf("tenant approve: %v", err)
	}
	return out
}

// treadyToRestore runs engage -> review -> restore-approve; actors req-1, appr-1, reviewer-1, rapprover-1.
func treadyToRestore(t *testing.T, s *containment.Store, tenant string) *containment.TenantSwitch {
	t.Helper()
	sw := tengage(t, s, tenant)
	rv, err := s.TenantReview(ctxTenant(tenant), sw.TenantSwitchID, sw.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil {
		t.Fatalf("tenant review: %v", err)
	}
	ra, err := s.TenantRestoreApprove(ctxTenant(tenant), sw.TenantSwitchID, rv.RowVersion, tenant, ctActor("rapprover-1"))
	if err != nil {
		t.Fatalf("tenant restore-approve: %v", err)
	}
	return ra
}

func allClasses() []containment.CommandClass {
	var out []containment.CommandClass
	for _, c := range strings.Split(containment.ClassList(), ", ") {
		out = append(out, containment.CommandClass(c))
	}
	return out
}

func TestTenantContainment_FullFlow_FiveDistinctPeople_AuditAndEvents(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	sw := tpropose(t, s, "tenant-a")
	if sw.Status != containment.StatusProposed || sw.IncidentRef != "INC-2026-0042" || sw.RowVersion != 1 {
		t.Fatalf("propose: %+v", sw)
	}
	// a proposal blocks nothing
	for _, c := range allClasses() {
		if err := s.Check(ctx, "le-1", c); err != nil {
			t.Fatalf("a tenant-wide proposal blocked %s: %v", c, err)
		}
	}
	eng, err := s.TenantApprove(ctx, sw.TenantSwitchID, sw.RowVersion, "tenant-a", ctActor("appr-1"))
	if err != nil || eng.Status != containment.StatusEngaged || eng.RowVersion != 2 {
		t.Fatalf("approve: %v %+v", err, eng)
	}
	rv, err := s.TenantReview(ctx, sw.TenantSwitchID, eng.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil || rv.ReviewedBy == nil || rv.RowVersion != 3 {
		t.Fatalf("review: %v %+v", err, rv)
	}
	ra, err := s.TenantRestoreApprove(ctx, sw.TenantSwitchID, rv.RowVersion, "tenant-a", ctActor("rapprover-1"))
	if err != nil || ra.RestoreApprovedBy == nil || *ra.RestoreApprovedBy != "rapprover-1" || ra.RowVersion != 4 {
		t.Fatalf("restore-approve: %v %+v", err, ra)
	}
	// still blocking until the restore itself
	if err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution); !ctIsContained(err) {
		t.Fatalf("restore approval lifted the block: %v", err)
	}
	out, err := s.TenantRestore(ctx, sw.TenantSwitchID, ra.RowVersion, "tenant-a", "backlog-recon-1", ctActor("restorer-1"))
	if err != nil || out.Status != containment.StatusRestored || out.RestoredBy == nil || *out.RestoredBy != "restorer-1" || out.RowVersion != 5 {
		t.Fatalf("restore: %v %+v", err, out)
	}
	for _, c := range allClasses() {
		if err := s.Check(ctx, "le-1", c); err != nil {
			t.Fatalf("restored tenant still blocks %s: %v", c, err)
		}
	}

	hist, err := s.TenantHistory(ctx, sw.TenantSwitchID)
	want := []string{"REQUESTED", "ENGAGED", "REVIEWED", "RESTORE_APPROVED", "RESTORED"}
	if err != nil || len(hist) != len(want) {
		t.Fatalf("history: %v %+v", err, hist)
	}
	actors := []string{"req-1", "appr-1", "reviewer-1", "rapprover-1", "restorer-1"}
	for i, h := range hist {
		if h.Action != want[i] || h.ActorID != actors[i] || h.IncidentRef != "INC-2026-0042" {
			t.Fatalf("history[%d] = %+v", i, h)
		}
	}
	if list, err := s.TenantList(ctx); err != nil || len(list) != 1 {
		t.Fatalf("list: %v %d", err, len(list))
	}
	if list, _ := s.TenantList(ctxTenant("tenant-b")); len(list) != 0 {
		t.Fatal("tenant-b listed tenant-a's switch")
	}
	if _, err := s.TenantGet(ctxTenant("tenant-b"), sw.TenantSwitchID); !errors.Is(err, containment.ErrTenantNotFound) {
		t.Fatalf("tenant-b read tenant-a's switch: %v", err)
	}

	// one outbox event per change, same transaction, canonical type, no legal entity
	rows, err := pool.Query(context.Background(), `SELECT event_type, legal_entity_id, payload FROM outbox_events WHERE aggregate_id=$1 ORDER BY created_at, outbox_event_id`, sw.TenantSwitchID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	wantEvents := map[string]string{
		"tenant_containment.requested": "requested", "tenant_containment.engaged": "engaged", "tenant_containment.reviewed": "reviewed",
		"tenant_containment.restore_approved": "restore-approved", "tenant_containment.restored": "restored"}
	seen := map[string]bool{}
	for rows.Next() {
		var et string
		var le string
		var payload []byte
		if err := rows.Scan(&et, &le, &payload); err != nil {
			t.Fatal(err)
		}
		fact, ok := wantEvents[et]
		if !ok || le != "" {
			t.Fatalf("unexpected event %q (legal entity %v)", et, le)
		}
		var env map[string]any
		_ = json.Unmarshal(payload, &env)
		if env["type"] != "com.zoikosuite.legal.filing-tenant-containment."+fact || env["event_type"] != et {
			t.Fatalf("event %s envelope: type=%v event_type=%v", et, env["type"], env["event_type"])
		}
		seen[et] = true
	}
	if len(seen) != len(wantEvents) {
		t.Fatalf("events written: %v", seen)
	}
}

func TestTenantContainment_StoreEnforcesDistinctPeopleAndRequirements(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	sw := tpropose(t, s, "tenant-a")

	// self approval
	_, err := s.TenantApprove(ctx, sw.TenantSwitchID, sw.RowVersion, "tenant-a", ctActor("req-1"))
	ctWantCoded(t, err, containment.ErrSelfApproval)
	// typed tenant confirmation, mandatory version
	_, err = s.TenantApprove(ctx, sw.TenantSwitchID, sw.RowVersion, "tenant-b", ctActor("appr-1"))
	ctWantCoded(t, err, containment.ErrTenantConfirm)
	_, err = s.TenantApprove(ctx, sw.TenantSwitchID, sw.RowVersion, "", ctActor("appr-1"))
	ctWantCoded(t, err, containment.ErrTenantConfirm)
	_, err = s.TenantApprove(ctx, sw.TenantSwitchID, 0, "tenant-a", ctActor("appr-1"))
	ctWantCoded(t, err, containment.ErrExpectedVersionRequired)
	// no review on a proposal, nothing engaged yet
	_, err = s.TenantReview(ctx, sw.TenantSwitchID, sw.RowVersion, "ev", "rev", ctActor("reviewer-1"))
	ctWantCoded(t, err, containment.ErrInvalidState)
	if err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution); err != nil {
		t.Fatalf("refused commands engaged the switch: %v", err)
	}
	eng, err := s.TenantApprove(ctx, sw.TenantSwitchID, sw.RowVersion, "tenant-a", ctActor("appr-1"))
	if err != nil {
		t.Fatal(err)
	}

	// review: not requester/approver; both refs required
	for _, actor := range []string{"req-1", "appr-1"} {
		_, err = s.TenantReview(ctx, sw.TenantSwitchID, eng.RowVersion, "ev", "rev", ctActor(actor))
		ctWantCoded(t, err, containment.ErrTenantIndependent)
	}
	if _, err = s.TenantReview(ctx, sw.TenantSwitchID, eng.RowVersion, "ev", " ", ctActor("reviewer-1")); err == nil {
		t.Fatal("review without a review_ref accepted")
	}
	// restore-approve before any review, restore before the approval
	_, err = s.TenantRestoreApprove(ctx, sw.TenantSwitchID, eng.RowVersion, "tenant-a", ctActor("rapprover-1"))
	ctWantCoded(t, err, containment.ErrTenantRestoreReq)
	_, err = s.TenantRestore(ctx, sw.TenantSwitchID, eng.RowVersion, "tenant-a", "recon", ctActor("restorer-1"))
	ctWantCoded(t, err, containment.ErrTenantRestoreReq)

	rv, err := s.TenantReview(ctx, sw.TenantSwitchID, eng.RowVersion, "ev-1", "rev-1", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	// a re-review replaces the first until the restore is approved
	rv, err = s.TenantReview(ctx, sw.TenantSwitchID, rv.RowVersion, "ev-2", "rev-2", ctActor("reviewer-2"))
	if err != nil || *rv.ReviewedBy != "reviewer-2" || *rv.EvidenceRef != "ev-2" {
		t.Fatalf("re-review: %v %+v", err, rv)
	}
	// restore-approver: none of requester, approver, reviewer
	for _, actor := range []string{"req-1", "appr-1", "reviewer-2"} {
		_, err = s.TenantRestoreApprove(ctx, sw.TenantSwitchID, rv.RowVersion, "tenant-a", ctActor(actor))
		ctWantCoded(t, err, containment.ErrTenantIndependent)
	}
	_, err = s.TenantRestoreApprove(ctx, sw.TenantSwitchID, rv.RowVersion, "tenant-b", ctActor("rapprover-1"))
	ctWantCoded(t, err, containment.ErrTenantConfirm)
	ra, err := s.TenantRestoreApprove(ctx, sw.TenantSwitchID, rv.RowVersion, "tenant-a", ctActor("rapprover-1"))
	if err != nil {
		t.Fatal(err)
	}
	// approving twice, or reviewing after the approval, is an invalid state
	_, err = s.TenantRestoreApprove(ctx, sw.TenantSwitchID, ra.RowVersion, "tenant-a", ctActor("rapprover-2"))
	ctWantCoded(t, err, containment.ErrInvalidState)
	_, err = s.TenantReview(ctx, sw.TenantSwitchID, ra.RowVersion, "ev-3", "rev-3", ctActor("reviewer-3"))
	ctWantCoded(t, err, containment.ErrInvalidState)
	// restorer: none of the four; reconciliation and tenant confirmation required
	for _, actor := range []string{"req-1", "appr-1", "reviewer-2", "rapprover-1"} {
		_, err = s.TenantRestore(ctx, sw.TenantSwitchID, ra.RowVersion, "tenant-a", "recon", ctActor(actor))
		ctWantCoded(t, err, containment.ErrTenantIndependent)
	}
	_, err = s.TenantRestore(ctx, sw.TenantSwitchID, ra.RowVersion, "tenant-a", "  ", ctActor("restorer-1"))
	ctWantCoded(t, err, containment.ErrTenantRestoreReq)
	_, err = s.TenantRestore(ctx, sw.TenantSwitchID, ra.RowVersion, "tenant-b", "recon", ctActor("restorer-1"))
	ctWantCoded(t, err, containment.ErrTenantConfirm)
	if err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution); !ctIsContained(err) {
		t.Fatalf("refused restores lifted the block: %v", err)
	}
	// no event was written for any refused change: only requested, engaged, reviewed x2, restore_approved
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_id=$1`, sw.TenantSwitchID).Scan(&n); err != nil || n != 5 {
		t.Fatalf("outbox rows = %d (%v), want 5", n, err)
	}
	hist, _ := s.TenantHistory(ctx, sw.TenantSwitchID)
	if len(hist) != 5 {
		t.Fatalf("audit rows = %d, want 5 (refused changes leave none)", len(hist))
	}
	out, err := s.TenantRestore(ctx, sw.TenantSwitchID, ra.RowVersion, "tenant-a", "recon", ctActor("restorer-1"))
	if err != nil || out.Status != containment.StatusRestored {
		t.Fatalf("restore: %v", err)
	}
	// terminal
	if _, err := s.TenantApprove(ctx, sw.TenantSwitchID, out.RowVersion, "tenant-a", ctActor("appr-2")); err == nil {
		t.Fatal("restored switch moved again")
	}
}

func TestTenantContainment_ProposeValidation_AndDefaultWindow(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	good := tproposeReq("tenant-a")
	for name, mut := range map[string]func(*containment.TenantProposeRequest){
		"no incident":  func(r *containment.TenantProposeRequest) { r.IncidentRef = "  " },
		"short":        func(r *containment.TenantProposeRequest) { r.Purpose = "short" },
		"past":         func(r *containment.TenantProposeRequest) { r.ExpiresAt = time.Now().Add(-time.Minute) },
		"far":          func(r *containment.TenantProposeRequest) { r.ExpiresAt = time.Now().Add(31 * 24 * time.Hour) },
		"no confirm":   func(r *containment.TenantProposeRequest) { r.ConfirmTenantID = "" },
		"wrong tenant": func(r *containment.TenantProposeRequest) { r.ConfirmTenantID = "tenant-b" },
	} {
		r := good
		mut(&r)
		if _, err := s.TenantPropose(ctx, r, ctActor("req-1")); err == nil {
			t.Fatalf("%s: invalid proposal accepted", name)
		}
	}
	// no tenant scope on the context
	if _, err := s.TenantPropose(context.Background(), good, ctActor("req-1")); err == nil {
		t.Fatal("proposal without a tenant accepted")
	}
	// expiry omitted: the 72 h default review deadline
	r := good
	r.ExpiresAt = time.Time{}
	sw, err := s.TenantPropose(ctx, r, ctActor("req-1"))
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(sw.ExpiresAt); d < 71*time.Hour || d > 73*time.Hour {
		t.Fatalf("default review deadline %v", d)
	}
}

func TestTenantContainment_DatabaseHoldsTheRulesWithoutTheStore(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := context.Background()
	sw := tpropose(t, s, "tenant-a")
	id := sw.TenantSwitchID
	refuses := func(name, q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err == nil {
			t.Fatalf("database accepted: %s", name)
		}
	}
	// insert rules
	refuses("insert engaged", `INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, status, incident_ref, purpose, requested_by, expires_at, approved_by, approved_at)
		VALUES ('x1','tenant-z','ENGAGED','INC','long enough purpose','a', now()+interval '1 day','b',now())`)
	refuses("blank incident", `INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, incident_ref, purpose, requested_by, expires_at)
		VALUES ('x2','tenant-z',' ','long enough purpose','a', now()+interval '1 day')`)
	refuses("short purpose", `INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, incident_ref, purpose, requested_by, expires_at)
		VALUES ('x3','tenant-z','INC','short','a', now()+interval '1 day')`)
	refuses("window over 30 days", `INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, incident_ref, purpose, requested_by, expires_at)
		VALUES ('x4','tenant-z','INC','long enough purpose','a', now()+interval '31 days')`)
	refuses("second open switch for the tenant", `INSERT INTO legal_tenant_containment (tenant_switch_id, tenant_id, incident_ref, purpose, requested_by, expires_at)
		VALUES ('x5','tenant-a','INC','long enough purpose','a', now()+interval '1 day')`)
	// proposal-stage rules
	refuses("self approval", `UPDATE legal_tenant_containment SET status='ENGAGED', approved_by=requested_by, approved_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("skip to restored", `UPDATE legal_tenant_containment SET status='RESTORED', reconciliation_ref='r', restored_by='z', restored_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("review on a proposal", `UPDATE legal_tenant_containment SET evidence_ref='e', review_ref='r', reviewed_by='rv', reviewed_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("identity change", `UPDATE legal_tenant_containment SET incident_ref='other' WHERE tenant_switch_id=$1`, id)
	refuses("expiry change", `UPDATE legal_tenant_containment SET expires_at=expires_at+interval '1 hour' WHERE tenant_switch_id=$1`, id)
	refuses("delete", `DELETE FROM legal_tenant_containment WHERE tenant_switch_id=$1`, id)

	eng, err := s.TenantApprove(ctxTenant("tenant-a"), id, sw.RowVersion, "tenant-a", ctActor("appr-1"))
	if err != nil {
		t.Fatal(err)
	}
	// engaged-stage rules
	refuses("change of approver", `UPDATE legal_tenant_containment SET approved_by='someone' WHERE tenant_switch_id=$1`, id)
	refuses("no-op change of an engaged switch", `UPDATE legal_tenant_containment SET status='ENGAGED' WHERE tenant_switch_id=$1`, id)
	refuses("reviewer == requester", `UPDATE legal_tenant_containment SET evidence_ref='e', review_ref='r', reviewed_by=requested_by, reviewed_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("reviewer == approver", `UPDATE legal_tenant_containment SET evidence_ref='e', review_ref='r', reviewed_by=approved_by, reviewed_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("review without evidence", `UPDATE legal_tenant_containment SET review_ref='r', reviewed_by='rv', reviewed_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("restore approval without a review", `UPDATE legal_tenant_containment SET restore_approved_by='ra', restore_approved_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("restore without restore approval", `UPDATE legal_tenant_containment SET status='RESTORED', evidence_ref='e', review_ref='r', reviewed_by='rv', reviewed_at=now(),
		reconciliation_ref='x', restored_by='z', restored_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("back to proposed", `UPDATE legal_tenant_containment SET status='PROPOSED' WHERE tenant_switch_id=$1`, id)
	refuses("cancel an engaged switch", `UPDATE legal_tenant_containment SET status='CANCELLED' WHERE tenant_switch_id=$1`, id)

	rv, err := s.TenantReview(ctxTenant("tenant-a"), id, eng.RowVersion, "ev", "rev", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	refuses("restore approver == reviewer", `UPDATE legal_tenant_containment SET restore_approved_by=reviewed_by, restore_approved_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("restore approver == requester", `UPDATE legal_tenant_containment SET restore_approved_by=requested_by, restore_approved_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("restore approver == approver", `UPDATE legal_tenant_containment SET restore_approved_by=approved_by, restore_approved_at=now() WHERE tenant_switch_id=$1`, id)
	ra, err := s.TenantRestoreApprove(ctxTenant("tenant-a"), id, rv.RowVersion, "tenant-a", ctActor("rapprover-1"))
	if err != nil {
		t.Fatal(err)
	}
	refuses("review changes after restore approval", `UPDATE legal_tenant_containment SET evidence_ref='changed' WHERE tenant_switch_id=$1`, id)
	refuses("restore approval changes", `UPDATE legal_tenant_containment SET restore_approved_by='other' WHERE tenant_switch_id=$1`, id)
	for _, who := range []string{"requested_by", "approved_by", "reviewed_by", "restore_approved_by"} {
		refuses("restorer == "+who, `UPDATE legal_tenant_containment SET status='RESTORED', reconciliation_ref='x', restored_by=`+who+`, restored_at=now() WHERE tenant_switch_id=$1`, id)
	}
	refuses("restore without reconciliation", `UPDATE legal_tenant_containment SET status='RESTORED', restored_by='restorer-1', restored_at=now() WHERE tenant_switch_id=$1`, id)
	refuses("restore fields while engaged", `UPDATE legal_tenant_containment SET reconciliation_ref='x' WHERE tenant_switch_id=$1`, id)

	// the database also lets the legitimate restore through, and nothing else afterwards
	if _, err := s.TenantRestore(ctxTenant("tenant-a"), id, ra.RowVersion, "tenant-a", "recon", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	refuses("move after restore", `UPDATE legal_tenant_containment SET status='ENGAGED' WHERE tenant_switch_id=$1`, id)
	refuses("delete after restore", `DELETE FROM legal_tenant_containment WHERE tenant_switch_id=$1`, id)
	refuses("audit update", `UPDATE legal_tenant_containment_audit SET actor_id='x'`)
	refuses("audit delete", `DELETE FROM legal_tenant_containment_audit`)
	refuses("audit blank actor", `INSERT INTO legal_tenant_containment_audit (tenant_switch_id, tenant_id, incident_ref, action, actor_id, to_status, row_version) VALUES ('a','t','i','X',' ','Y',1)`)
	// version bumps by exactly one per change regardless of what the writer asks for
	var v int64
	if err := pool.QueryRow(ctx, `SELECT row_version FROM legal_tenant_containment WHERE tenant_switch_id=$1`, id).Scan(&v); err != nil || v != 5 {
		t.Fatalf("row_version = %d (%v), want 5", v, err)
	}
}

func TestTenantContainment_CheckBlocksEveryClassAndEntity_OnlyThatTenant(t *testing.T) {
	s, _ := containmentStore(t)
	engaged := tengage(t, s, "tenant-a")
	if len(allClasses()) < 2 {
		t.Fatalf("class list unexpectedly short: %v", allClasses())
	}
	for _, entity := range []string{"le-1", "le-2", "le-never-seen"} {
		for _, c := range allClasses() {
			err := s.Check(ctxTenant("tenant-a"), entity, c)
			var ce *containment.ContainedError
			if !errors.As(err, &ce) || ce.Scope != containment.ScopeTenantWide || ce.SwitchID != engaged.TenantSwitchID || ce.Class != c {
				t.Fatalf("%s/%s: want tenant-wide containment, got %v", entity, c, err)
			}
		}
	}
	// another tenant is unaffected
	for _, c := range allClasses() {
		if err := s.Check(ctxTenant("tenant-b"), "le-1", c); err != nil {
			t.Fatalf("tenant-b contained for %s: %v", c, err)
		}
	}
	// an unusable request is still refused as unavailable, never allowed
	ctWantCoded(t, s.Check(ctxTenant("tenant-a"), "", containment.ClassPermitConflictResolution), containment.ErrUnavailable)
	ctWantCoded(t, s.Check(ctxTenant("tenant-a"), "le-1", containment.CommandClass("OTHER")), containment.ErrUnavailable)
}

func TestTenantContainment_CoexistsWithPerEntitySwitches(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	ent := ctEngage(t, s, ctx, "le-1", containment.ClassPermitConflictResolution) // per-entity switch
	// per-entity behaviour is unchanged while no tenant-wide switch exists
	err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution)
	var ce *containment.ContainedError
	if !errors.As(err, &ce) || ce.SwitchID != ent.SwitchID || ce.Scope != containment.ScopeEntity || !strings.HasPrefix(ce.SwitchID, "csw-") {
		t.Fatalf("per-entity refusal changed: %v", err)
	}
	if err := s.Check(ctx, "le-2", containment.ClassPermitConflictResolution); err != nil {
		t.Fatalf("per-entity switch spread to another entity: %v", err)
	}

	// both engaged: the tenant-wide switch is named first, and all classes/entities block
	tsw := treadyToRestore(t, s, "tenant-a")
	if !errors.As(s.Check(ctx, "le-1", containment.ClassPermitConflictResolution), &ce) || ce.Scope != containment.ScopeTenantWide {
		t.Fatalf("both engaged: want the tenant-wide switch first, got %v", ce)
	}
	if !errors.As(s.Check(ctx, "le-2", containment.ClassPermitEvidenceVerification), &ce) || ce.Scope != containment.ScopeTenantWide {
		t.Fatalf("other entity under tenant-wide: %v", ce)
	}
	// restoring the tenant-wide switch does not lift the per-entity one
	if _, err := s.TenantRestore(ctx, tsw.TenantSwitchID, tsw.RowVersion, "tenant-a", "recon", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	if !errors.As(s.Check(ctx, "le-1", containment.ClassPermitConflictResolution), &ce) || ce.Scope != containment.ScopeEntity || ce.SwitchID != ent.SwitchID {
		t.Fatalf("after tenant restore the per-entity switch must still block: %v", ce)
	}
	if err := s.Check(ctx, "le-2", containment.ClassPermitConflictResolution); err != nil {
		t.Fatalf("after tenant restore other entities must be free: %v", err)
	}
	// and the reverse: restoring a per-entity switch does not lift a tenant-wide one
	tsw2 := tengage(t, s, "tenant-a")
	rv, err := s.Review(ctx, ent.SwitchID, ent.RowVersion, "ev", "rev", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(ctx, ent.SwitchID, rv.RowVersion, "recon", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	if !errors.As(s.Check(ctx, "le-1", containment.ClassPermitConflictResolution), &ce) || ce.Scope != containment.ScopeTenantWide || ce.SwitchID != tsw2.TenantSwitchID {
		t.Fatalf("per-entity restore lifted the tenant-wide switch: %v", ce)
	}
}

func TestTenantContainment_ExpiryNeverReleases(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	sw := tengage(t, s, "tenant-a")
	for _, q := range []string{
		`ALTER TABLE legal_tenant_containment DISABLE TRIGGER trg_legal_tenant_containment_guard`,
		`ALTER TABLE legal_tenant_containment DROP CONSTRAINT ck_tenant_containment_window`,
		`UPDATE legal_tenant_containment SET expires_at = now() - interval '1 hour' WHERE tenant_switch_id='` + sw.TenantSwitchID + `'`,
		`ALTER TABLE legal_tenant_containment ENABLE TRIGGER trg_legal_tenant_containment_guard`,
	} {
		if _, err := pool.Exec(context.Background(), q); err != nil {
			t.Fatal(q, err)
		}
	}
	for _, c := range allClasses() {
		if err := s.Check(ctx, "le-1", c); !ctIsContained(err) {
			t.Fatalf("an expired engaged tenant-wide switch released %s: %v", c, err)
		}
	}
	got, _ := s.TenantGet(ctx, sw.TenantSwitchID)
	if !got.OverdueReview || got.Status != containment.StatusEngaged {
		t.Fatalf("want overdue and engaged, got %+v", got)
	}
	// the restore flow still works past the deadline
	rv, err := s.TenantReview(ctx, sw.TenantSwitchID, got.RowVersion, "ev", "rev", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	ra, err := s.TenantRestoreApprove(ctx, sw.TenantSwitchID, rv.RowVersion, "tenant-a", ctActor("rapprover-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.TenantRestore(ctx, sw.TenantSwitchID, ra.RowVersion, "tenant-a", "recon", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	// a proposal cannot outlive its expiry
	p := tpropose(t, s, "tenant-a")
	for _, q := range []string{
		`ALTER TABLE legal_tenant_containment DISABLE TRIGGER trg_legal_tenant_containment_guard`,
		`UPDATE legal_tenant_containment SET expires_at = now() - interval '1 minute' WHERE tenant_switch_id='` + p.TenantSwitchID + `'`,
		`ALTER TABLE legal_tenant_containment ENABLE TRIGGER trg_legal_tenant_containment_guard`,
	} {
		if _, err := pool.Exec(context.Background(), q); err != nil {
			t.Fatal(q, err)
		}
	}
	_, err = s.TenantApprove(ctx, p.TenantSwitchID, p.RowVersion, "tenant-a", ctActor("appr-1"))
	ctWantCoded(t, err, containment.ErrExpired)
}

func TestTenantContainment_CancelOnlyAProposal(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	p := tpropose(t, s, "tenant-a")
	c, err := s.TenantCancel(ctx, p.TenantSwitchID, p.RowVersion, ctActor("req-1"))
	if err != nil || c.Status != containment.StatusCancelled {
		t.Fatalf("cancel: %v", err)
	}
	e := tengage(t, s, "tenant-a") // a fresh proposal may follow a cancelled one
	_, err = s.TenantCancel(ctx, e.TenantSwitchID, e.RowVersion, ctActor("req-1"))
	ctWantCoded(t, err, containment.ErrInvalidState)
	if err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution); !ctIsContained(err) {
		t.Fatal("cancelling an engaged switch lifted it")
	}
}

func TestTenantContainment_ConfigurationUnavailable_DeniesNeverAllows(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	// the tenant-wide table cannot be read (migration not applied): EVERY class answers unavailable, not allowed
	if _, err := pool.Exec(context.Background(), `ALTER TABLE legal_tenant_containment RENAME TO legal_tenant_containment_x`); err != nil {
		t.Fatal(err)
	}
	var errs []error
	for _, c := range allClasses() {
		errs = append(errs, s.Check(ctx, "le-1", c))
	}
	_, _ = pool.Exec(context.Background(), `ALTER TABLE legal_tenant_containment_x RENAME TO legal_tenant_containment`)
	for _, err := range errs {
		ctWantCoded(t, err, containment.ErrUnavailable)
	}
	// the tenant-wide routes' store also fails, never succeeding silently
	if _, err := containment.NewStore(nil).TenantPropose(ctx, tproposeReq("tenant-a"), ctActor("req-1")); err == nil {
		t.Fatal("store without a database accepted a proposal")
	}
	if err := s.Check(ctx, "le-1", containment.ClassPermitConflictResolution); err != nil {
		t.Fatalf("check after restoring the table: %v", err)
	}
}

func TestTenantContainment_ConcurrencyAndIdempotency(t *testing.T) {
	s, _ := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	var ok, dup atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.TenantPropose(ctx, tproposeReq("tenant-a"), ctActor("req-1"))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, containment.ErrTenantAlreadyOpen):
				dup.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || dup.Load() != 7 {
		t.Fatalf("concurrent propose: %d won, %d refused", ok.Load(), dup.Load())
	}
	// a second tenant has its own slot
	if _, err := s.TenantPropose(ctxTenant("tenant-b"), tproposeReq("tenant-b"), ctActor("req-1")); err != nil {
		t.Fatalf("tenant-b blocked by tenant-a's proposal: %v", err)
	}
	list, _ := s.TenantList(ctx)
	var approved atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.TenantApprove(ctx, list[0].TenantSwitchID, list[0].RowVersion, "tenant-a", ctActor("appr-"+string(rune('a'+i)))); err == nil {
				approved.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if approved.Load() != 1 {
		t.Fatalf("concurrent approve: %d succeeded", approved.Load())
	}
	// a replay of the approve with the old version is a stale-version conflict, and changes nothing
	_, err := s.TenantApprove(ctx, list[0].TenantSwitchID, list[0].RowVersion, "tenant-a", ctActor("appr-z"))
	var cf *containment.ConflictError
	if !errors.As(err, &cf) {
		t.Fatalf("replayed approve: %v", err)
	}
	cur, _ := s.TenantGet(ctx, list[0].TenantSwitchID)
	if cur.RowVersion != list[0].RowVersion+1 {
		t.Fatalf("replay changed the row: version %d", cur.RowVersion)
	}
	// concurrent restore-approvals and restores of one switch: exactly one each
	rv, err := s.TenantReview(ctx, cur.TenantSwitchID, cur.RowVersion, "ev", "rev", ctActor("reviewer-1"))
	if err != nil {
		t.Fatal(err)
	}
	var ra atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.TenantRestoreApprove(ctx, rv.TenantSwitchID, rv.RowVersion, "tenant-a", ctActor("rapprover-"+string(rune('a'+i)))); err == nil {
				ra.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if ra.Load() != 1 {
		t.Fatalf("concurrent restore-approve: %d succeeded", ra.Load())
	}
	cur, _ = s.TenantGet(ctx, rv.TenantSwitchID)
	var restored atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.TenantRestore(ctx, cur.TenantSwitchID, cur.RowVersion, "tenant-a", "recon", ctActor("restorer-"+string(rune('a'+i)))); err == nil {
				restored.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if restored.Load() != 1 {
		t.Fatalf("concurrent restore: %d succeeded", restored.Load())
	}
	hist, _ := s.TenantHistory(ctx, cur.TenantSwitchID)
	if len(hist) != 5 {
		t.Fatalf("audit rows = %d, want exactly 5 (one per successful change)", len(hist))
	}
}

func TestTenantContainment_MigrationUpDownUp(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := context.Background()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up, down := read("000019_tenant_wide_containment.up.sql"), read("000019_tenant_wide_containment.down.sql")

	// applying up again is harmless (idempotent)
	if _, err := pool.Exec(ctx, up); err != nil {
		t.Fatalf("up twice: %v", err)
	}
	// down is refused while a switch is open, and the block stays
	sw := tengage(t, s, "tenant-a")
	if _, err := pool.Exec(ctx, down); err == nil || !strings.Contains(err.Error(), "000019 down refused") {
		t.Fatalf("down while engaged: %v", err)
	}
	if err := s.Check(ctxTenant("tenant-a"), "le-1", containment.ClassPermitConflictResolution); !ctIsContained(err) {
		t.Fatalf("a refused down migration released the block: %v", err)
	}
	// down is refused for a proposal as well
	other := tpropose(t, s, "tenant-b")
	if _, err := pool.Exec(ctx, down); err == nil {
		t.Fatal("down while a proposal is open")
	}
	if _, err := s.TenantCancel(ctxTenant("tenant-b"), other.TenantSwitchID, other.RowVersion, ctActor("req-1")); err != nil {
		t.Fatal(err)
	}
	// restore the engaged one, then down succeeds
	rv, _ := s.TenantReview(ctxTenant("tenant-a"), sw.TenantSwitchID, sw.RowVersion, "ev", "rev", ctActor("reviewer-1"))
	ra, _ := s.TenantRestoreApprove(ctxTenant("tenant-a"), sw.TenantSwitchID, rv.RowVersion, "tenant-a", ctActor("rapprover-1"))
	if _, err := s.TenantRestore(ctxTenant("tenant-a"), sw.TenantSwitchID, ra.RowVersion, "tenant-a", "recon", ctActor("restorer-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, down); err != nil {
		t.Fatalf("down with nothing open: %v", err)
	}
	var tables int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('legal_tenant_containment','legal_tenant_containment_audit')`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("tables left after down: %d (%v)", tables, err)
	}
	var fns int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc WHERE proname IN ('legal_tenant_containment_guard','legal_tenant_containment_audit_guard')`).Scan(&fns); err != nil || fns != 0 {
		t.Fatalf("functions left after down: %d (%v)", fns, err)
	}
	// with the table gone, a gated command is refused as unavailable (deploy the migration before the code)
	ctWantCoded(t, s.Check(ctxTenant("tenant-a"), "le-1", containment.ClassPermitConflictResolution), containment.ErrUnavailable)
	// the per-entity tables are untouched by 000019 down
	var perEntity int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class WHERE relname IN ('legal_containment_switches','legal_containment_audit')`).Scan(&perEntity); err != nil || perEntity != 2 {
		t.Fatalf("per-entity tables after down: %d (%v)", perEntity, err)
	}
	// up again: fully working
	if _, err := pool.Exec(ctx, up); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if err := s.Check(ctxTenant("tenant-a"), "le-1", containment.ClassPermitConflictResolution); err != nil {
		t.Fatalf("check after re-up: %v", err)
	}
	tengage(t, s, "tenant-c")
	if err := s.Check(ctxTenant("tenant-c"), "le-1", containment.ClassPermitConflictResolution); !ctIsContained(err) {
		t.Fatalf("switch after re-up: %v", err)
	}
}
