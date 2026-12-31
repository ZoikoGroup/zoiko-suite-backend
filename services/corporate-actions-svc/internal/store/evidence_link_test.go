package store_test

import (
	"context"
	"errors"
	"testing"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

func successorOf(ref string) *domain.SuccessorEvidence {
	return &domain.SuccessorEvidence{EvidenceType: "TRANSFER_INSTRUMENT", DocumentRef: ref, DigestSHA256: "cd" + evDigest[2:]}
}

func supersede(ref string) domain.SupersedeEvidenceLinkRequest {
	return domain.SupersedeEvidenceLinkRequest{Disposition: domain.LinkSuperseded, Reason: "wrong instrument attached", EffectiveDate: "2026-03-01",
		Source: "audit finding 12", Successor: successorOf(ref)}
}

func TestEvidenceLink_SupersessionIsAppendOnlyAndTwoPerson(t *testing.T) {
	f := newShareFixture(t, 1000)
	pool := rawPool(t)
	issue := f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	bad := evidence(domain.EvidenceSubjectShareTxn, issue.TxnID, "vault://doc/wrong")
	if err := f.s.AttachEvidence(f.ctx, bad); err != nil {
		t.Fatal(err)
	}
	snap, err := f.s.CertifySnapshot(f.ctx, "le-1", "2026-02-01", "certifier")
	if err != nil {
		t.Fatal(err)
	}

	link, err := f.s.GetEvidenceLink(f.ctx, bad.EvidenceID)
	if err != nil || link.LinkStatus != domain.LinkActive || link.LinkVersion != 1 || !link.ActivelyRelied {
		t.Fatalf("a new link: %+v %v", link, err)
	}
	// A stale expected_version is a 409 version_conflict and nothing is written.
	stale := store.WithExpectedVersion(f.ctx, 7)
	_, err = f.s.ProposeEvidenceSupersession(stale, bad.EvidenceID, "proposer", "corr-1", supersede("vault://doc/right"), domain.CheckVerified, "")
	var vc *domain.VersionConflict
	if !errors.As(err, &vc) || vc.Current != 1 || vc.Expected != 7 {
		t.Fatalf("stale version: %v", err)
	}
	prop, err := f.s.ProposeEvidenceSupersession(store.WithExpectedVersion(f.ctx, 1), bad.EvidenceID, "proposer", "corr-1",
		supersede("vault://doc/right"), domain.CheckVerified, "")
	if err != nil || prop.Status != domain.SupersessionProposed || prop.PriorDocumentRef != "vault://doc/wrong" || prop.PriorDigest != evDigest ||
		prop.CorrelationID != "corr-1" || prop.EffectiveDate != "2026-03-01" || prop.ProposedAt.IsZero() {
		t.Fatalf("proposal: %+v %v", prop, err)
	}
	// Until a second person approves, nothing about the link changes.
	if after, _ := f.s.GetEvidenceLink(f.ctx, bad.EvidenceID); after.LinkStatus != domain.LinkActive || after.LinkVersion != 1 {
		t.Fatalf("a proposal changed the link: %+v", after)
	}
	// The proposer, or anyone acting for them, cannot approve; the database says the same.
	if _, err := f.s.ApproveEvidenceSupersession(f.ctx, bad.EvidenceID, prop.SupersessionID, "proposer", "", "corr-2"); !errors.Is(err, domain.ErrAttestationNotIndependent) {
		t.Fatalf("self-approval: %v", err)
	}
	if _, err := f.s.ApproveEvidenceSupersession(f.ctx, bad.EvidenceID, prop.SupersessionID, "approver", "PROPOSER", "corr-2"); !errors.Is(err, domain.ErrAttestationNotIndependent) {
		t.Fatalf("approving as the proposer's delegate: %v", err)
	}
	if _, err := f.s.ApproveEvidenceSupersession(f.ctx, "evd-other", prop.SupersessionID, "approver", "", "corr-2"); !errors.Is(err, domain.ErrEvidenceLinkNotFound) {
		t.Fatalf("another link: %v", err)
	}
	if _, err := f.s.ApproveEvidenceSupersession(store.WithExpectedVersion(f.ctx, 9), bad.EvidenceID, prop.SupersessionID, "approver", "", "corr-2"); !errors.As(err, &vc) {
		t.Fatalf("stale approval: %v", err)
	}
	done, err := f.s.ApproveEvidenceSupersession(f.ctx, bad.EvidenceID, prop.SupersessionID, "approver", "", "corr-2")
	if err != nil || done.Status != domain.SupersessionApproved || done.ApprovedBy != "approver" || done.SuccessorEvidenceID == "" ||
		!done.ManifestRebuildRequired || done.LinkVersion != 2 {
		t.Fatalf("approval: %+v %v", done, err)
	}
	if _, err := f.s.ApproveEvidenceSupersession(f.ctx, bad.EvidenceID, prop.SupersessionID, "approver", "", "corr-3"); !errors.Is(err, domain.ErrSupersessionDecided) {
		t.Fatalf("approved twice: %v", err)
	}

	// The incorrect reference is preserved as recorded, marked SUPERSEDED and no longer relied upon; the successor is a new
	// ACTIVE link on the same record.
	list, err := f.s.ListEvidence(f.ctx, domain.EvidenceSubjectShareTxn, issue.TxnID)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}
	for _, e := range list {
		switch e.EvidenceID {
		case bad.EvidenceID:
			if e.LinkStatus != domain.LinkSuperseded || e.ActivelyRelied || e.DocumentRef != "vault://doc/wrong" || e.DigestSHA256 != evDigest ||
				e.SupersededByEvidenceID != done.SuccessorEvidenceID || e.LinkVersion != 2 {
				t.Errorf("prior link: %+v", e)
			}
		case done.SuccessorEvidenceID:
			if e.LinkStatus != domain.LinkActive || !e.ActivelyRelied || e.DocumentRef != "vault://doc/right" || e.DocumentCheck != domain.CheckVerified {
				t.Errorf("successor link: %+v", e)
			}
		default:
			t.Errorf("unexpected link %+v", e)
		}
	}
	if _, err := f.s.ProposeEvidenceSupersession(f.ctx, bad.EvidenceID, "proposer", "", supersede("vault://doc/again"), domain.CheckVerified, ""); !errors.Is(err, domain.ErrEvidenceLinkNotActive) {
		t.Fatalf("superseding a superseded link: %v", err)
	}
	// Past certified snapshots are untouched: same row, same hash, still current. Supersession does not touch them.
	after, err := f.s.GetSnapshot(f.ctx, snap.SnapshotID)
	if err != nil || after.ContentHash != snap.ContentHash || !after.Current {
		t.Fatalf("snapshot: %+v %v", after, err)
	}
	var n int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM ownership_snapshots`).Scan(&n)
	if n != 1 {
		t.Fatalf("snapshots: %d", n)
	}
	// Append-only, whatever the caller: no edits, no deletes, and the original evidence row is intact.
	for _, q := range []string{`UPDATE register_evidence_link_events SET reason = 'x'`, `DELETE FROM register_evidence_link_events`,
		`UPDATE register_evidence SET document_ref = 'x'`, `DELETE FROM register_evidence`} {
		if _, err := pool.Exec(context.Background(), q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	// The database refuses an approval by the proposer even if the store were bypassed.
	prop2, err := f.s.ProposeEvidenceSupersession(f.ctx, done.SuccessorEvidenceID, "proposer", "", domain.SupersedeEvidenceLinkRequest{
		Disposition: domain.LinkDisputed, Reason: "contested", EffectiveDate: "2026-03-02", Source: "secretary"}, "", "")
	if err != nil || prop2.Disposition != domain.LinkDisputed {
		t.Fatalf("dispute: %+v %v", prop2, err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO register_evidence_link_events (link_event_id, tenant_id, legal_entity_id, evidence_id, event_type,
		proposal_id, disposition, resulting_status, link_version_after, effective_date, reason, source, actor_id)
		VALUES ('raw-1','tenant-a','le-1','`+done.SuccessorEvidenceID+`','SUPERSESSION_APPROVED','`+prop2.SupersessionID+`','DISPUTED','DISPUTED',2,
		'2026-03-02','r','s','PROPOSER')`); err == nil {
		t.Error("the database accepted the proposer approving their own proposal")
	}
	disputed, err := f.s.ApproveEvidenceSupersession(f.ctx, done.SuccessorEvidenceID, prop2.SupersessionID, "approver", "", "")
	if err != nil || disputed.SuccessorEvidenceID != "" {
		t.Fatalf("approving a dispute: %+v %v", disputed, err)
	}
	if l, _ := f.s.GetEvidenceLink(f.ctx, done.SuccessorEvidenceID); l.LinkStatus != domain.LinkDisputed || l.ActivelyRelied {
		t.Fatalf("a disputed link is kept but not relied on: %+v", l)
	}
	if _, err := f.s.GetEvidenceLink(tenantCtx("tenant-b"), bad.EvidenceID); !errors.Is(err, domain.ErrEvidenceLinkNotFound) {
		t.Fatalf("another tenant: %v", err)
	}
}

func TestEvidenceLink_ProposalsMadeBeforeAChangeCannotBeApprovedAfterIt(t *testing.T) {
	f := newShareFixture(t, 1000)
	issue := f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	e := evidence(domain.EvidenceSubjectShareTxn, issue.TxnID, "vault://doc/a")
	if err := f.s.AttachEvidence(f.ctx, e); err != nil {
		t.Fatal(err)
	}
	dispute := domain.SupersedeEvidenceLinkRequest{Disposition: domain.LinkDisputed, Reason: "r", EffectiveDate: "2026-03-02", Source: "s"}
	p1, err := f.s.ProposeEvidenceSupersession(f.ctx, e.EvidenceID, "proposer", "", dispute, "", "")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := f.s.ProposeEvidenceSupersession(f.ctx, e.EvidenceID, "proposer", "", supersede("vault://doc/b"), domain.CheckNotChecked, domain.ReasonNotConfigured)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ApproveEvidenceSupersession(f.ctx, e.EvidenceID, p1.SupersessionID, "approver", "", ""); err != nil {
		t.Fatal(err)
	}
	var vc *domain.VersionConflict
	if _, err := f.s.ApproveEvidenceSupersession(f.ctx, e.EvidenceID, p2.SupersessionID, "approver", "", ""); !errors.As(err, &vc) {
		t.Fatalf("a proposal that predates a change to the link: %v", err)
	}
}

func TestEvidenceLink_RestrictedLinkLeavesEveryNormalRead(t *testing.T) {
	f := newShareFixture(t, 1000)
	pool := rawPool(t)
	if err := f.s.AttachEvidence(f.ctx, evidence(domain.EvidenceSubjectShareClass, f.class.ShareClassID, "vault://doc/kept")); err != nil {
		t.Fatal(err)
	}
	mis := evidence(domain.EvidenceSubjectShareClass, f.class.ShareClassID, "vault://doc/passport")
	if err := f.s.AttachEvidence(f.ctx, mis); err != nil {
		t.Fatal(err)
	}
	before, _ := f.s.ShareClassCapital(f.ctx, f.class.ShareClassID, "2026-03-01")
	if before.EvidenceCount != 2 || before.ActiveEvidenceCount != 2 {
		t.Fatalf("counts before: %+v", before)
	}
	if _, err := f.s.RestrictEvidenceLink(store.WithExpectedVersion(f.ctx, 4), mis.EvidenceID, "privacy", "corr", domain.RestrictEvidenceLinkRequest{
		RestrictionClass: "PERSONAL_DATA", Reason: "identity document attached by mistake"}); err == nil {
		t.Fatal("stale expected_version accepted")
	}
	r, err := f.s.RestrictEvidenceLink(f.ctx, mis.EvidenceID, "privacy", "corr", domain.RestrictEvidenceLinkRequest{
		RestrictionClass: "PERSONAL_DATA", Reason: "identity document attached by mistake"})
	if err != nil || r.LinkVersion != 2 || r.DeletionPerformed || !r.ManifestRebuildRequired {
		t.Fatalf("restrict: %+v %v", r, err)
	}
	// Gone from the list, the counts and every command; present in the table (nothing is deleted here).
	list, _ := f.s.ListEvidence(f.ctx, domain.EvidenceSubjectShareClass, f.class.ShareClassID)
	if len(list) != 1 || list[0].DocumentRef != "vault://doc/kept" {
		t.Fatalf("list after restriction: %+v", list)
	}
	after, _ := f.s.ShareClassCapital(f.ctx, f.class.ShareClassID, "2026-03-01")
	if after.EvidenceCount != 1 || after.ActiveEvidenceCount != 1 {
		t.Fatalf("counts after: %+v", after)
	}
	if _, err := f.s.GetEvidenceLink(f.ctx, mis.EvidenceID); !errors.Is(err, domain.ErrEvidenceLinkNotFound) {
		t.Fatalf("a restricted link is out of normal reads: %v", err)
	}
	if _, err := f.s.ProposeEvidenceSupersession(f.ctx, mis.EvidenceID, "p", "", supersede("vault://doc/x"), "", ""); !errors.Is(err, domain.ErrEvidenceLinkNotFound) {
		t.Fatalf("superseding a restricted link: %v", err)
	}
	var n int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM register_evidence WHERE evidence_id = $1`, mis.EvidenceID).Scan(&n)
	if n != 1 {
		t.Fatalf("restriction must not delete: %d", n)
	}
}

func TestListEvidenceSupersessions_FindsProposalsByStatusAndHidesRestrictedLinks(t *testing.T) {
	f := newShareFixture(t, 1000)
	issue := f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	other := f.run(t, domain.ShareTxnIssue, 100, "", "bob", "2026-01-11")
	sub := domain.EvidenceSubjectShareTxn
	wrong := evidence(sub, issue.TxnID, "vault://doc/wrong")
	mis := evidence(sub, issue.TxnID, "vault://doc/passport")
	for _, e := range []*domain.RegisterEvidence{wrong, mis} {
		if err := f.s.AttachEvidence(f.ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	prop, err := f.s.ProposeEvidenceSupersession(store.WithExpectedVersion(f.ctx, 1), wrong.EvidenceID, "proposer", "c1", supersede("vault://doc/right"), domain.CheckVerified, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ProposeEvidenceSupersession(store.WithExpectedVersion(f.ctx, 1), mis.EvidenceID, "proposer", "c2", supersede("vault://doc/else"), domain.CheckVerified, ""); err != nil {
		t.Fatal(err)
	}

	pending, err := f.s.ListEvidenceSupersessions(f.ctx, sub, issue.TxnID, "PROPOSED")
	if err != nil || len(pending) != 2 || pending[0].SupersessionID != prop.SupersessionID || pending[0].Status != domain.SupersessionProposed || pending[0].ProposedBy != "proposer" {
		t.Fatalf("pending: %+v %v", pending, err)
	}
	if _, err := f.s.ApproveEvidenceSupersession(f.ctx, wrong.EvidenceID, prop.SupersessionID, "approver", "", "c3"); err != nil {
		t.Fatal(err)
	}
	if pending, _ = f.s.ListEvidenceSupersessions(f.ctx, sub, issue.TxnID, "PROPOSED"); len(pending) != 1 || pending[0].EvidenceID != mis.EvidenceID {
		t.Fatalf("pending after one approval: %+v", pending)
	}
	if done, _ := f.s.ListEvidenceSupersessions(f.ctx, sub, issue.TxnID, "APPROVED"); len(done) != 1 || done[0].Status != domain.SupersessionApproved || done[0].ApprovedBy != "approver" {
		t.Fatalf("approved: %+v", done)
	}
	if all, _ := f.s.ListEvidenceSupersessions(f.ctx, sub, issue.TxnID, ""); len(all) != 2 {
		t.Fatalf("all: %+v", all)
	}
	// Another change has none, another tenant cannot read this one, and a restricted link drops out of the list.
	if got, err := f.s.ListEvidenceSupersessions(f.ctx, sub, other.TxnID, ""); err != nil || len(got) != 0 {
		t.Errorf("another change: %+v %v", got, err)
	}
	if _, err := f.s.ListEvidenceSupersessions(tenantCtx("tenant-b"), sub, issue.TxnID, ""); err == nil {
		t.Error("another tenant listed the proposals")
	}
	if _, err := f.s.RestrictEvidenceLink(f.ctx, mis.EvidenceID, "privacy", "c4", domain.RestrictEvidenceLinkRequest{
		RestrictionClass: "PERSONAL_DATA", Reason: "identity document attached by mistake"}); err != nil {
		t.Fatal(err)
	}
	if left, _ := f.s.ListEvidenceSupersessions(f.ctx, sub, issue.TxnID, "PROPOSED"); len(left) != 0 {
		t.Errorf("a proposal against a restricted link is still listed: %+v", left)
	}
}
