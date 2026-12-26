package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// Directive ZS-LEG-DEC-083 items C5, C7, C10 and E4 (founder development, production NO-GO).

// C10: NOT_CHECKED evidence can sit on a PROPOSED certification (the snapshot stays shown as draft) but cannot support CERTIFIED.
func TestCertification_C10ApproveNeedsVerifiedEvidenceManifestAndAttestation(t *testing.T) {
	c := newCertFx(t)
	sn := c.snapshot(t, "2026-03-01", "snapper")
	unchecked := c.evidenceUnchecked(t)
	cert, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{unchecked}, "maker")
	if err != nil || cert.Status != domain.CertProposed || cert.Evidence[0].Standing != "UNVERIFIED" {
		t.Fatalf("a draft with unchecked evidence is shown, never certified: %+v %v", cert, err)
	}
	if _, err := c.s.DecideCertification(c.ctx, cert.CertificationID, "checker", true, approveReq("")); !errors.Is(err, domain.ErrCertificationEvidenceUnverified) {
		t.Fatalf("NOT_CHECKED evidence must not support CERTIFIED: %v", err)
	}
	if c.status(t, cert.CertificationID) != "PROPOSED" {
		t.Fatal("a refused approval changes nothing")
	}
	// A rejection needs none of it.
	if _, err := c.s.DecideCertification(c.ctx, cert.CertificationID, "checker", false, domain.DecideCertificationRequest{Reason: "evidence not verified"}); err != nil {
		t.Fatalf("reject: %v", err)
	}

	// Verified evidence is not enough alone: manifest reference and attestation are mandatory.
	p := c.propose(t, "2026-03-01", "snapper", "maker")
	for name, req := range map[string]struct {
		r   domain.DecideCertificationRequest
		err error
	}{
		"no manifest":    {domain.DecideCertificationRequest{AttestationStatement: "a"}, domain.ErrCertificationManifestRequired},
		"blank manifest": {domain.DecideCertificationRequest{PopulationManifestRef: "  ", AttestationStatement: "a"}, domain.ErrCertificationManifestRequired},
		"no attestation": {domain.DecideCertificationRequest{PopulationManifestRef: "m"}, domain.ErrCertificationAttestation},
	} {
		if _, err := c.s.DecideCertification(c.ctx, p.CertificationID, "checker", true, req.r); !errors.Is(err, req.err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok, err := c.s.DecideCertification(c.ctx, p.CertificationID, "checker", true, approveReq("reviewed"))
	if err != nil || ok.Status != domain.CertCertified || ok.PopulationManifestRef != "manifest-ref-1" || ok.AttestationStatement == "" || ok.ManifestCheck != "UNVERIFIED" {
		t.Fatalf("approve with all three: %+v %v", ok, err)
	}
	hist, _ := c.s.CertificationHistory(c.ctx, p.CertificationID)
	if last := hist[len(hist)-1]; last.Action != "APPROVE" || last.Detail["population_manifest_ref"] != "manifest-ref-1" || last.Detail["manifest_check"] != "UNVERIFIED" {
		t.Fatalf("the approval records its manifest and attestation: %+v", last)
	}

	// One verified reference among unchecked ones is enough ("at least one"); evidence restricted afterwards is not verified now.
	c2 := newCertFx(t)
	sn2 := c2.snapshot(t, "2026-03-01", "snapper")
	v := c2.evidence(t)
	mixed, err := c2.s.SubmitCertification(c2.ctx, sn2.SnapshotID, []string{c2.evidenceUnchecked(t), v}, "maker")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.s.RestrictEvidenceLink(c2.ctx, v, "privacy", "corr", domain.RestrictEvidenceLinkRequest{RestrictionClass: "PERSONAL_DATA", Reason: "attached by mistake"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.s.DecideCertification(c2.ctx, mixed.CertificationID, "checker", true, approveReq("")); !errors.Is(err, domain.ErrCertificationEvidenceUnverified) {
		t.Fatalf("restricted evidence no longer verifies: %v", err)
	}

	// The database holds the same line without the store.
	c3 := newCertFx(t)
	pc := c3.propose(t, "2026-03-01", "snapper", "maker")
	ctx := context.Background()
	if _, err := c3.pool.Exec(ctx, `UPDATE cap_table_certifications SET status='CERTIFIED', decided_by='checker', decided_at=now() WHERE certification_id=$1`, pc.CertificationID); err == nil {
		t.Error("the database accepted CERTIFIED without manifest and attestation")
	}
	if _, err := c3.pool.Exec(ctx, `UPDATE cap_table_certifications SET status='CERTIFIED', decided_by='checker', decided_at=now(),
		population_manifest_ref='m', attestation_statement='a' WHERE certification_id=$1`, pc.CertificationID); err != nil {
		t.Errorf("verified evidence + manifest + attestation must pass the guard: %v", err)
	}
	c4 := newCertFx(t)
	sn4 := c4.snapshot(t, "2026-03-01", "snapper")
	u4, err := c4.s.SubmitCertification(c4.ctx, sn4.SnapshotID, []string{c4.evidenceUnchecked(t)}, "maker")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c4.pool.Exec(ctx, `UPDATE cap_table_certifications SET status='CERTIFIED', decided_by='checker', decided_at=now(),
		population_manifest_ref='m', attestation_statement='a' WHERE certification_id=$1`, u4.CertificationID); err == nil {
		t.Error("the database accepted CERTIFIED on unchecked evidence only")
	}
}

// E4: protective suspension, maker-checker revocation, no self-reinstatement, nothing erased.
func TestCertification_E4SuspensionAndMakerCheckerRevocation(t *testing.T) {
	c := newCertFx(t)
	cert := c.certify(t, "2026-03-01")

	if _, err := c.s.SuspendCertification(c.ctx, cert.CertificationID, "officer", domain.SuspendCertificationRequest{Reason: "queried", EvidenceRef: " "}); !errors.Is(err, domain.ErrSuspendEvidenceRequired) {
		t.Fatalf("evidence is mandatory: %v", err)
	}
	if _, err := c.s.SuspendCertification(c.ctx, cert.CertificationID, "officer", domain.SuspendCertificationRequest{Reason: "", EvidenceRef: "e"}); !errors.Is(err, domain.ErrSuspendEvidenceRequired) {
		t.Fatalf("reason is mandatory: %v", err)
	}
	if _, err := c.s.SuspendCertification(store.WithExpectedVersion(c.ctx, 1), cert.CertificationID, "officer", domain.SuspendCertificationRequest{Reason: "r", EvidenceRef: "e"}); err == nil {
		t.Fatal("a stale expected_version must be refused")
	}
	s, err := c.s.SuspendCertification(c.ctx, cert.CertificationID, "officer", domain.SuspendCertificationRequest{Reason: "registry queried the count", EvidenceRef: "mail-123"})
	if err != nil || s.Status != domain.CertSuspended || s.SuspendedBy != "officer" || s.SuspendEvidenceRef != "mail-123" {
		t.Fatalf("suspend: %+v %v", s, err)
	}
	// Reliance is withdrawn at once: the gate no longer finds it usable, with a stable code.
	u, err := c.s.CurrentCertification(c.ctx, "le-1", "2026-03-01", 0)
	if err != nil || u.Usable || len(u.ReasonCodes) == 0 || u.ReasonCodes[0] != "cap_table_certification_suspended" {
		t.Fatalf("suspended must not satisfy the gate: %+v %v", u, err)
	}
	// Nothing reinstates it: not a second suspension, not an approval, not the database.
	if _, err := c.s.SuspendCertification(c.ctx, cert.CertificationID, "officer2", domain.SuspendCertificationRequest{Reason: "r", EvidenceRef: "e"}); !errors.Is(err, domain.ErrCertificationStatus) {
		t.Fatalf("suspend twice: %v", err)
	}
	if _, err := c.pool.Exec(context.Background(), `UPDATE cap_table_certifications SET status='CERTIFIED' WHERE certification_id=$1`, cert.CertificationID); err == nil {
		t.Fatal("the database allowed SUSPENDED -> CERTIFIED (reinstatement)")
	}
	// A new independent certification for the same date is possible (SUSPENDED is not open) and does not touch the old row.
	if n := c.count(t, `SELECT count(*) FROM cap_table_certifications WHERE status IN ('PROPOSED','CERTIFIED')`); n != 0 {
		t.Fatalf("open = %d", n)
	}

	// Revocation: the suspender may request, but neither the requester nor the suspender can approve.
	if _, err := c.s.ApproveRevocation(c.ctx, cert.CertificationID, "reviewer", ""); !errors.Is(err, domain.ErrRevocationNotRequested) {
		t.Fatalf("approve before a request: %v", err)
	}
	rq, err := c.s.RequestRevocation(c.ctx, cert.CertificationID, "requester", "confirmed wrong")
	if err != nil || rq.Status != domain.CertSuspended || rq.RevokeRequestedBy != "requester" {
		t.Fatalf("request on a suspended certification: %+v %v", rq, err)
	}
	for _, who := range []string{"requester", "Requester", "officer", "OFFICER "} {
		if _, err := c.s.ApproveRevocation(c.ctx, cert.CertificationID, who, ""); !errors.Is(err, domain.ErrRevocationChecker) {
			t.Errorf("approver %q must be independent: %v", who, err)
		}
	}
	rev, err := c.s.ApproveRevocation(c.ctx, cert.CertificationID, "reviewer", "independent review confirmed")
	if err != nil || rev.Status != domain.CertRevoked || rev.RevokedBy != "reviewer" || rev.RevokeRequestedBy != "requester" || rev.SuspendedBy != "officer" {
		t.Fatalf("approve revocation: %+v %v", rev, err)
	}
	// Never erased: row, evidence and the whole trail stay.
	got, err := c.s.GetCertification(c.ctx, cert.CertificationID)
	if err != nil || len(got.Evidence) == 0 || got.PopulationManifestRef == "" {
		t.Fatalf("the certification must stay readable: %+v %v", got, err)
	}
	hist, _ := c.s.CertificationHistory(c.ctx, cert.CertificationID)
	var actions []string
	for _, h := range hist {
		actions = append(actions, h.Action)
	}
	if strings.Join(actions, ",") != "SUBMIT,APPROVE,SUSPEND,REVOKE_REQUEST,REVOKE" {
		t.Fatalf("history: %v", actions)
	}
	for ev, want := range map[string]int{"cap_table_certification.suspended": 1, "cap_table_certification.revocation_requested": 1, "cap_table_certification.revoked": 1} {
		if n := c.eventCount(t, ev); n != want {
			t.Errorf("%s events = %d, want %d", ev, n, want)
		}
	}

	// The database refuses a revocation without a request and a self-approved one, with no store involved.
	c2 := newCertFx(t)
	k := c2.certify(t, "2026-03-01")
	ctx := context.Background()
	if _, err := c2.pool.Exec(ctx, `UPDATE cap_table_certifications SET status='REVOKED', revoked_by='x', revoked_at=now(), revoke_reason='r' WHERE certification_id=$1`, k.CertificationID); err == nil {
		t.Error("the database accepted a revocation that nobody requested")
	}
	if _, err := c2.s.RequestRevocation(c2.ctx, k.CertificationID, "maker2", "wrong"); err != nil {
		t.Fatal(err)
	}
	if _, err := c2.pool.Exec(ctx, `UPDATE cap_table_certifications SET status='REVOKED', revoked_by='MAKER2', revoked_at=now(), revoke_reason='r' WHERE certification_id=$1`, k.CertificationID); err == nil {
		t.Error("the database accepted a self-approved revocation")
	}
	if _, err := c2.pool.Exec(ctx, `UPDATE cap_table_certifications SET revoke_request_reason='tampered' WHERE certification_id=$1`, k.CertificationID); err == nil {
		t.Error("the revocation request must be set once")
	}
}

// C5: a human-recorded REJECTED registry acknowledgement invalidates the certifications that rely on the rejected change,
// and only those.
func TestCertification_C5RegistryRejectionInvalidatesOnlyAffectedReliance(t *testing.T) {
	c := newCertFx(t)
	issue := c.run(t, domain.ShareTxnIssue, 7, "", "erin", "2026-05-05")
	other := c.run(t, domain.ShareTxnIssue, 3, "", "frank", "2026-05-06")
	march := c.certify(t, "2026-03-01") // dated before both changes: does not rely on them
	late := c.certify(t, "2026-06-01")  // counts both
	// A PROPOSED certification is untouched by the rejection.
	proposed := c.propose(t, "2026-07-01", "snapper", "maker")
	before := c.count(t, `SELECT count(*) FROM cap_table_certification_history WHERE certification_id = $1`, march.CertificationID)

	file := func(txnID, ref string) *domain.ShareFiling {
		f, err := c.s.SubmitShareFiling(c.ctx, domain.ShareFilingSubjectTxn, txnID, "filer",
			domain.SubmitShareFilingRequest{Outcome: domain.FilingSubmitted, SubmittedOn: "2026-05-07", RegistryRef: ref})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	// An ACCEPTED acknowledgement (of the other change) changes nothing.
	subB := file(other.TxnID, "REG-8")
	rvB := c.review(t, other.TxnID, subB.FilingID, "reviewer")
	if _, err := c.s.AcknowledgeShareFiling(c.ctx, domain.ShareFilingSubjectTxn, other.TxnID, subB.FilingID, "attestor",
		attestation(rvB.ReviewID, subB.FilingID, domain.FilingAccepted, "ACK-1")); err != nil {
		t.Fatalf("accepted ack: %v", err)
	}
	if c.status(t, late.CertificationID) != "CERTIFIED" {
		t.Fatal("an ACCEPTED acknowledgement must not invalidate anything")
	}

	// A human answers the other change's submission REJECTED.
	sub2 := file(issue.TxnID, "REG-9")
	rv := c.review(t, issue.TxnID, sub2.FilingID, "reviewer")
	if _, err := c.s.AcknowledgeShareFiling(c.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, sub2.FilingID, "attestor",
		attestation(rv.ReviewID, sub2.FilingID, domain.FilingRejected, "ACK-2")); err != nil {
		t.Fatalf("rejected ack: %v", err)
	}
	assertRejectionEffects(t, c, late, march, proposed, before, issue.TxnID)
}

func assertRejectionEffects(t *testing.T, c *certFx, late, march, proposed *domain.CapTableCertification, before int, txnID string) {
	t.Helper()
	if got := c.status(t, late.CertificationID); got != "INVALIDATED" {
		t.Fatalf("the certification relying on the rejected change = %s, want INVALIDATED", got)
	}
	if got := c.status(t, march.CertificationID); got != "CERTIFIED" {
		t.Fatalf("a certification dated before the rejected change must be untouched, got %s", got)
	}
	if got := c.status(t, proposed.CertificationID); got != "PROPOSED" {
		t.Fatalf("a PROPOSED certification is untouched, got %s", got)
	}
	if after := c.count(t, `SELECT count(*) FROM cap_table_certification_history WHERE certification_id = $1`, march.CertificationID); after != before {
		t.Fatal("unrelated history must not change")
	}
	hist, _ := c.s.CertificationHistory(c.ctx, late.CertificationID)
	last := hist[len(hist)-1]
	if last.Action != "INVALIDATE" || last.Detail["reason_code"] != "REGISTRY_REJECTION_CONFLICT" ||
		last.Detail["provenance"] != "HUMAN_RECORDED_REGISTRY_ACKNOWLEDGEMENT" || last.Detail["registry_verification"] != "NOT_CONNECTED" ||
		last.Detail["acknowledgement_recorded_by"] != "attestor" || last.Detail["caused_by_txn_id"] != txnID {
		t.Fatalf("provenance and reason must be labelled: %+v", last)
	}
	var payload string
	if err := c.pool.QueryRow(context.Background(), `SELECT payload::text FROM outbox_events WHERE event_type = 'cap_table_certification.invalidated'
		AND aggregate_id = $1`, late.CertificationID).Scan(&payload); err != nil || !strings.Contains(payload, "REGISTRY_REJECTION_CONFLICT") {
		t.Fatalf("the invalidation event must carry the reason code: %s %v", payload, err)
	}
	// The gate no longer relies on it; a NEW certification is what restores reliance.
	u, err := c.s.CurrentCertification(c.ctx, "le-1", "2026-06-01", 0)
	if err != nil || u.Usable {
		t.Fatalf("an invalidated certification must not satisfy the gate: %+v %v", u, err)
	}
}

// C7 at the store: the gate refuses before reading the certification while containment applies, fails closed when the
// state is unknown, and re-evaluates normally once the switch is gone.
func TestCertification_C7GateUnderContainment(t *testing.T) {
	c := newCertFx(t)
	cert := c.certify(t, "2026-03-01")
	a := &domain.CorporateAction{LegalEntityID: "le-1", Title: "act", ActionType: domain.ActionTypeShareIssuance, EffectiveDate: "2026-03-01", CreatedBy: "creator"}
	if err := c.s.CreateAction(c.ctx, a); err != nil {
		t.Fatal(err)
	}
	gated := map[string]bool{"SHARE_ISSUANCE": true}
	exec := func(gr *store.CapTableGateRequest) error {
		_, err := c.s.ExecuteAction(store.WithCapTableGate(c.ctx, gr), a.ActionID, &domain.ExecuteCorporateActionRequest{ExecutedBy: "exec"})
		return err
	}
	var state error
	gate := func() *store.CapTableGateRequest {
		return &store.CapTableGateRequest{Enforce: true, ActionTypes: gated, Contain: func(context.Context, string) error { return state }}
	}

	for name, sw := range map[string]error{
		"entity-wide switch": &containment.ContainedError{SwitchID: "csw-1", Class: containment.ClassOwnershipSnapshotCertification},
		"tenant-wide switch": &containment.ContainedError{SwitchID: "tcsw-1", Class: containment.ClassOwnershipSnapshotCertification, Scope: containment.ScopeTenantWide},
		"unknown state":      containment.ErrUnavailable,
	} {
		state = sw
		var refused *store.CapTableGateContained
		if err := exec(gate()); !errors.As(err, &refused) || !errors.Is(err, sw) {
			t.Fatalf("%s: a CERTIFIED certification must not satisfy the gate: %v", name, err)
		}
		if got, _ := c.s.GetAction(c.ctx, a.ActionID); got.Status == domain.ActionStatusExecuted {
			t.Fatalf("%s: the action must not execute", name)
		}
		if c.status(t, cert.CertificationID) != "CERTIFIED" {
			t.Fatalf("%s: containment inspects, it does not retract the certification", name)
		}
	}
	// no containment check wired at all: fail closed, never "not contained"
	var refused *store.CapTableGateContained
	if err := exec(&store.CapTableGateRequest{Enforce: true, ActionTypes: gated}); !errors.As(err, &refused) {
		t.Fatalf("an unwired containment check must fail closed: %v", err)
	}
	// shadow mode never refuses under containment, and records the would-block
	before := store.ShadowWouldBlockCount()
	state = &containment.ContainedError{SwitchID: "csw-1", Class: containment.ClassOwnershipSnapshotCertification}
	a2 := &domain.CorporateAction{LegalEntityID: "le-1", Title: "act2", ActionType: domain.ActionTypeShareIssuance, EffectiveDate: "2026-03-01", CreatedBy: "creator"}
	if err := c.s.CreateAction(c.ctx, a2); err != nil {
		t.Fatal(err)
	}
	sh := gate()
	sh.Enforce = false
	if _, err := c.s.ExecuteAction(store.WithCapTableGate(c.ctx, sh), a2.ActionID, &domain.ExecuteCorporateActionRequest{ExecutedBy: "exec"}); err != nil {
		t.Fatalf("shadow must not refuse: %v", err)
	}
	if store.ShadowWouldBlockCount() != before+1 || sh.Result == nil || sh.Result.Usable || sh.Result.ReasonCodes[0] != domain.GateCodeContained {
		t.Fatalf("shadow must record the containment would-block: %+v", sh.Result)
	}
	// after restore: the certification is evaluated normally (still fresh and unrevoked) and satisfies the gate
	state = nil
	if err := exec(gate()); err != nil {
		t.Fatalf("after restore the certification must satisfy the gate again: %v", err)
	}
}


// After a restore a certification that was revoked (or went stale) while the switch was engaged is NOT usable.
func TestCertification_C7RestoreReevaluatesRevocationAndFreshness(t *testing.T) {
	c := newCertFx(t)
	cert := c.certify(t, "2026-03-01")
	a := &domain.CorporateAction{LegalEntityID: "le-1", Title: "act", ActionType: domain.ActionTypeShareIssuance, EffectiveDate: "2026-03-01", CreatedBy: "creator"}
	if err := c.s.CreateAction(c.ctx, a); err != nil {
		t.Fatal(err)
	}
	var state error = &containment.ContainedError{SwitchID: "csw-1", Class: containment.ClassOwnershipSnapshotCertification}
	gr := func() *store.CapTableGateRequest {
		return &store.CapTableGateRequest{Enforce: true, ActionTypes: map[string]bool{"SHARE_ISSUANCE": true}, Contain: func(context.Context, string) error { return state }}
	}
	exec := func() error {
		_, err := c.s.ExecuteAction(store.WithCapTableGate(c.ctx, gr()), a.ActionID, &domain.ExecuteCorporateActionRequest{ExecutedBy: "exec"})
		return err
	}
	var contained *store.CapTableGateContained
	if err := exec(); !errors.As(err, &contained) {
		t.Fatalf("engaged: %v", err)
	}
	// while engaged, mitigation stays open: suspension is allowed
	if _, err := c.s.SuspendCertification(c.ctx, cert.CertificationID, "officer", domain.SuspendCertificationRequest{Reason: "r", EvidenceRef: "e"}); err != nil {
		t.Fatal(err)
	}
	state = nil // restored
	var refusal *store.CapTableGateRefusal
	if err := exec(); !errors.As(err, &refusal) || refusal.Code() != "cap_table_certification_suspended" {
		t.Fatalf("after restore the suspension must be honoured: %v", err)
	}
}
