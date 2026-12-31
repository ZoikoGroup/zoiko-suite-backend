package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// L20 phase 1: cap-table certification, its gate and its invalidation. Needs TEST_DATABASE_URL (a throwaway database).

type certFx struct {
	*shareFixture
	pool *pgxpool.Pool
	seq  int
}

func newCertFx(t *testing.T) *certFx {
	t.Helper()
	f := newShareFixture(t, 1000)
	f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	return &certFx{shareFixture: f, pool: rawPool(t)}
}

func noContainment(context.Context, string) error { return nil }

func approveReq(reason string) domain.DecideCertificationRequest {
	return domain.DecideCertificationRequest{Reason: reason, PopulationManifestRef: "manifest-ref-1", AttestationStatement: "I attest independently"}
}

// evidence attaches VERIFIED evidence (the vault verified the digest when it was attached).
func (c *certFx) evidence(t *testing.T) string {
	t.Helper()
	c.seq++
	e := evidence(domain.EvidenceSubjectShareClass, c.class.ShareClassID, "doc-"+strings.Repeat("x", c.seq))
	e.DocumentCheck, e.DocumentCheckReason = domain.CheckVerified, ""
	if err := c.s.AttachEvidence(c.ctx, e); err != nil {
		t.Fatalf("attach evidence: %v", err)
	}
	return e.EvidenceID
}

// evidenceUnchecked attaches NOT_CHECKED evidence (vault not configured).
func (c *certFx) evidenceUnchecked(t *testing.T) string {
	t.Helper()
	c.seq++
	e := evidence(domain.EvidenceSubjectShareClass, c.class.ShareClassID, "doc-"+strings.Repeat("x", c.seq))
	if err := c.s.AttachEvidence(c.ctx, e); err != nil {
		t.Fatalf("attach evidence: %v", err)
	}
	return e.EvidenceID
}

func (c *certFx) snapshot(t *testing.T, asOf, by string) *domain.OwnershipSnapshot {
	t.Helper()
	sn, err := c.s.CertifySnapshot(c.ctx, "le-1", asOf, by)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return sn
}

func (c *certFx) propose(t *testing.T, asOf, snapBy, maker string) *domain.CapTableCertification {
	t.Helper()
	sn := c.snapshot(t, asOf, snapBy)
	cert, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{c.evidence(t)}, maker)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	return cert
}

func (c *certFx) certify(t *testing.T, asOf string) *domain.CapTableCertification {
	t.Helper()
	p := c.propose(t, asOf, "snapper", "maker")
	out, err := c.s.DecideCertification(c.ctx, p.CertificationID, "checker", true, approveReq(""))
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	return out
}

func (c *certFx) status(t *testing.T, id string) string {
	t.Helper()
	var s string
	if err := c.pool.QueryRow(context.Background(), `SELECT status FROM cap_table_certifications WHERE certification_id = $1`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (c *certFx) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := c.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (c *certFx) eventCount(t *testing.T, eventType string) int {
	return c.count(t, `SELECT count(*) FROM outbox_events WHERE event_type = $1`, eventType)
}

func TestCertification_MakerCheckerLifecycleHistoryAndEvents(t *testing.T) {
	c := newCertFx(t)
	sn := c.snapshot(t, "2026-03-01", "snapper")
	ev := c.evidence(t)
	cert, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{ev}, "maker")
	if err != nil || cert.Status != domain.CertProposed || cert.RowVersion != 1 {
		t.Fatalf("submit: %+v %v", cert, err)
	}
	// Evidence is shown as it stands (copied from the evidence row, never upgraded here).
	if len(cert.Evidence) != 1 || cert.Evidence[0].DocumentCheck != "VERIFIED" || cert.Evidence[0].Standing != "VERIFIED" {
		t.Fatalf("evidence must be shown as recorded: %+v", cert.Evidence)
	}
	if cert.HolderIdentity != "UNVERIFIED" || cert.RegistryAcceptance != "NOT_CONNECTED" || cert.ScopeStatement == "" || len(cert.NotCertified) == 0 {
		t.Fatalf("scope statements missing: %+v", cert)
	}
	// The checker is not the maker, nor the person who certified the snapshot, however the id is cased.
	for _, who := range []string{"maker", "MAKER", " maker ", "snapper", "Snapper"} {
		if _, err := c.s.DecideCertification(c.ctx, cert.CertificationID, who, true, approveReq("")); !errors.Is(err, domain.ErrCertificationChecker) {
			t.Errorf("checker %q: %v", who, err)
		}
	}
	// expected_version is compared under the row lock.
	if _, err := c.s.DecideCertification(store.WithExpectedVersion(c.ctx, 9), cert.CertificationID, "checker", true, approveReq("")); err == nil {
		t.Fatal("a stale expected_version must be refused")
	}
	if _, err := c.s.DecideCertification(c.ctx, cert.CertificationID, "checker", false, domain.DecideCertificationRequest{Reason: "  "}); !errors.Is(err, domain.ErrCertificationReason) {
		t.Fatalf("a rejection needs a reason: %v", err)
	}
	ok, err := c.s.DecideCertification(store.WithExpectedVersion(c.ctx, 1), cert.CertificationID, "checker", true, approveReq("reviewed"))
	if err != nil || ok.Status != domain.CertCertified || ok.DecidedBy != "checker" || ok.RowVersion != 2 {
		t.Fatalf("approve: %+v %v", ok, err)
	}
	if _, err := c.s.DecideCertification(c.ctx, cert.CertificationID, "checker2", true, approveReq("")); !errors.Is(err, domain.ErrCertificationStatus) {
		t.Fatalf("deciding twice: %v", err)
	}
	// Revoke is maker-checker (directive 083 E4): reason mandatory, only CERTIFIED or SUSPENDED, version checked.
	if _, err := c.s.RequestRevocation(c.ctx, cert.CertificationID, "revoker", " "); !errors.Is(err, domain.ErrCertificationReason) {
		t.Fatalf("revoke without a reason: %v", err)
	}
	if _, err := c.s.RequestRevocation(store.WithExpectedVersion(c.ctx, 1), cert.CertificationID, "revoker", "wrong"); err == nil {
		t.Fatal("revoke with a stale version must be refused")
	}
	if _, err := c.s.ApproveRevocation(c.ctx, cert.CertificationID, "approver", ""); !errors.Is(err, domain.ErrRevocationNotRequested) {
		t.Fatalf("approving without a request: %v", err)
	}
	req, err := c.s.RequestRevocation(c.ctx, cert.CertificationID, "revoker", "counsel withdrew reliance")
	if err != nil || req.Status != domain.CertCertified || req.RevokeRequestedBy != "revoker" || req.RowVersion != 3 {
		t.Fatalf("request: %+v %v", req, err)
	}
	if _, err := c.s.RequestRevocation(c.ctx, cert.CertificationID, "other", "again"); !errors.Is(err, domain.ErrRevocationAlreadyRequested) {
		t.Fatalf("request twice: %v", err)
	}
	for _, who := range []string{"revoker", "REVOKER "} {
		if _, err := c.s.ApproveRevocation(c.ctx, cert.CertificationID, who, ""); !errors.Is(err, domain.ErrRevocationChecker) {
			t.Fatalf("self approval %q: %v", who, err)
		}
	}
	if _, err := c.s.ApproveRevocation(store.WithExpectedVersion(c.ctx, 1), cert.CertificationID, "approver", ""); err == nil {
		t.Fatal("approve with a stale version must be refused")
	}
	rev, err := c.s.ApproveRevocation(c.ctx, cert.CertificationID, "approver", "")
	if err != nil || rev.Status != domain.CertRevoked || rev.RevokedBy != "approver" || rev.RevokeReason != "counsel withdrew reliance" {
		t.Fatalf("revoke: %+v %v", rev, err)
	}
	if _, err := c.s.ApproveRevocation(c.ctx, cert.CertificationID, "approver2", ""); !errors.Is(err, domain.ErrCertificationStatus) {
		t.Fatalf("revoke twice: %v", err)
	}
	hist, err := c.s.CertificationHistory(c.ctx, cert.CertificationID)
	if err != nil || len(hist) != 4 || hist[0].Action != "SUBMIT" || hist[1].Action != "APPROVE" || hist[2].Action != "REVOKE_REQUEST" || hist[3].Action != "REVOKE" || hist[3].ToStatus != "REVOKED" {
		t.Fatalf("history: %+v %v", hist, err)
	}
	for ev, want := range map[string]int{"cap_table_certification.submitted": 1, "cap_table_certification.certified": 1,
		"cap_table_certification.revoked": 1, "cap_table_certification.revocation_requested": 1, "cap_table_certification.rejected": 0, "cap_table_certification.invalidated": 0} {
		if got := c.eventCount(t, ev); got != want {
			t.Errorf("%s events = %d, want %d", ev, got, want)
		}
	}
	// A rejection is terminal.
	p := c.propose(t, "2026-03-01", "snapper", "maker")
	rj, err := c.s.DecideCertification(c.ctx, p.CertificationID, "checker", false, domain.DecideCertificationRequest{Reason: "numbers do not tie to the minute book"})
	if err != nil || rj.Status != domain.CertRejected {
		t.Fatalf("reject: %+v %v", rj, err)
	}
	if _, err := c.s.RequestRevocation(c.ctx, p.CertificationID, "revoker", "x"); !errors.Is(err, domain.ErrCertificationStatus) {
		t.Fatalf("a rejected certification cannot be revoked: %v", err)
	}
	if _, err := c.s.GetCertification(c.ctx, "ctc-missing"); !errors.Is(err, domain.ErrCertificationNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestCertification_SubmitRules(t *testing.T) {
	c := newCertFx(t)
	sn := c.snapshot(t, "2026-03-01", "snapper")
	if _, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, nil, "maker"); !errors.Is(err, domain.ErrCertificationNoEvidence) {
		t.Fatalf("no evidence: %v", err)
	}
	if _, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{"evd-nope"}, "maker"); !errors.Is(err, domain.ErrCertificationEvidence) {
		t.Fatalf("unknown evidence: %v", err)
	}
	if _, err := c.s.SubmitCertification(c.ctx, "ows-nope", []string{c.evidence(t)}, "maker"); !errors.Is(err, domain.ErrSnapshotNotFound) {
		t.Fatalf("unknown snapshot: %v", err)
	}
	// Evidence of another legal entity is refused.
	other := &domain.ShareClass{LegalEntityID: "le-2", ClassCode: "ORD", Name: "Ordinary", AuthorizedQuantity: 10, VotingRights: true, CreatedBy: "secretary"}
	if err := c.s.CreateShareClass(c.ctx, other); err != nil {
		t.Fatal(err)
	}
	foreign := evidence(domain.EvidenceSubjectShareClass, other.ShareClassID, "doc-foreign")
	if err := c.s.AttachEvidence(c.ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{foreign.EvidenceID}, "maker"); !errors.Is(err, domain.ErrCertificationEvidence) {
		t.Fatalf("another entity's evidence: %v", err)
	}
	// Restricted evidence cannot be cited, and one cited earlier is not disclosed once restricted.
	ev := c.evidence(t)
	cert, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{ev}, "maker")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.RestrictEvidenceLink(c.ctx, ev, "privacy", "corr", domain.RestrictEvidenceLinkRequest{RestrictionClass: "PERSONAL_DATA", Reason: "identity document attached by mistake"}); err != nil {
		t.Fatal(err)
	}
	got, err := c.s.GetCertification(c.ctx, cert.CertificationID)
	if err != nil || len(got.Evidence) != 0 {
		t.Fatalf("restricted evidence must not be disclosed: %+v %v", got.Evidence, err)
	}
	snap2 := c.snapshot(t, "2026-04-01", "snapper")
	if _, err := c.s.SubmitCertification(c.ctx, snap2.SnapshotID, []string{ev}, "maker"); !errors.Is(err, domain.ErrCertificationEvidence) {
		t.Fatalf("citing restricted evidence: %v", err)
	}
	// A second proposal for the same date supersedes the PROPOSED one (history says so); only one stays open.
	second, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{c.evidence(t)}, "maker")
	if err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if c.status(t, cert.CertificationID) != "SUPERSEDED" || c.status(t, second.CertificationID) != "PROPOSED" {
		t.Fatal("the earlier proposal must be superseded by the new one")
	}
	if n := c.count(t, `SELECT count(*) FROM cap_table_certifications WHERE status IN ('PROPOSED','CERTIFIED')`); n != 1 {
		t.Fatalf("open certifications = %d, want 1", n)
	}
	// A still-true CERTIFIED certification is never quietly replaced: it must be revoked first.
	if _, err := c.s.DecideCertification(c.ctx, second.CertificationID, "checker", true, approveReq("")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{c.evidence(t)}, "maker"); !errors.Is(err, domain.ErrCertificationOpen) {
		t.Fatalf("a certified one is still open: %v", err)
	}
	// A snapshot that is no longer current cannot be proposed.
	c.run(t, domain.ShareTxnIssue, 10, "", "bob", "2026-02-01")
	if _, err := c.s.SubmitCertification(c.ctx, snap2.SnapshotID, []string{c.evidence(t)}, "maker"); !errors.Is(err, domain.ErrCertificationStale) {
		t.Fatalf("stale snapshot: %v", err)
	}
}

func TestCertification_InvalidatedInTheEffectTransactionNotByLaterOrRolledBackOnes(t *testing.T) {
	c := newCertFx(t)
	cert := c.certify(t, "2026-03-01")

	// An effect dated after the certified date leaves it alone.
	c.run(t, domain.ShareTxnIssue, 10, "", "bob", "2026-04-01")
	if got := c.status(t, cert.CertificationID); got != "CERTIFIED" {
		t.Fatalf("a later transaction must not invalidate: %s", got)
	}
	// An effect that is refused (invariant) rolls back with its invalidation: nothing recorded.
	bad := c.proposeTxn(t, domain.ShareTxnCancel, 100000, "alice", "", "2026-02-01")
	if _, err := c.s.ApproveShareTransaction(c.ctx, bad.TxnID, "approver"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.EffectShareTransaction(c.ctx, bad.TxnID, "secretary"); err == nil {
		t.Fatal("expected the invariant to refuse")
	}
	if got := c.status(t, cert.CertificationID); got != "CERTIFIED" || c.eventCount(t, "cap_table_certification.invalidated") != 0 {
		t.Fatalf("a rolled-back effect must leave no invalidation: %s", got)
	}
	// Registering a transaction (EFFECTIVE to REGISTERED) does not change the ledger and invalidates nothing.
	reg := c.run(t, domain.ShareTxnIssue, 5, "", "carol", "2026-04-02")
	if _, err := c.s.RegisterShareTransaction(c.ctx, reg.TxnID, "registrar", "reg-ref-1"); err != nil {
		t.Fatal(err)
	}
	if got := c.status(t, cert.CertificationID); got != "CERTIFIED" {
		t.Fatalf("registering must not invalidate: %s", got)
	}
	// A back-dated effect invalidates, in the same transaction, with the system actor, a history row and an event.
	txn := c.run(t, domain.ShareTxnTransfer, 50, "alice", "dave", "2026-02-15")
	if got := c.status(t, cert.CertificationID); got != "INVALIDATED" {
		t.Fatalf("status after a back-dated effect: %s", got)
	}
	hist, err := c.s.CertificationHistory(c.ctx, cert.CertificationID)
	last := hist[len(hist)-1]
	if err != nil || last.Action != "INVALIDATE" || last.ActorID != domain.SystemRegisterChangeActor || last.Detail["caused_by_txn_id"] != txn.TxnID {
		t.Fatalf("invalidation history: %+v %v", last, err)
	}
	if c.eventCount(t, "cap_table_certification.invalidated") != 1 {
		t.Fatal("the certification invalidation event must be in the outbox")
	}
	got, _ := c.s.GetCertification(c.ctx, cert.CertificationID)
	if got.InvalidatedByTxnID != txn.TxnID || got.InvalidatedAt == nil {
		t.Fatalf("invalidation details: %+v", got)
	}
	// A reversal that takes effect invalidates a certification too.
	cert2 := c.certify(t, "2026-05-01")
	rev, err := c.s.ReverseShareTransaction(c.ctx, reg.TxnID, "secretary", "wrong holder")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.ApproveShareTransaction(c.ctx, rev.TxnID, "approver"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.EffectShareTransaction(c.ctx, rev.TxnID, "secretary"); err != nil {
		t.Fatal(err)
	}
	if got := c.status(t, cert2.CertificationID); got != "INVALIDATED" {
		t.Fatalf("a reversal taking effect must invalidate: %s", got)
	}
}

// propose proposes a transaction without approving it.
func (c *certFx) proposeTxn(t *testing.T, typ domain.ShareTxnType, qty int64, from, to, date string) *domain.ShareTransaction {
	return c.shareFixture.propose(t, typ, qty, from, to, date)
}

func TestCertification_GateShadowEnforcingAndFailClosed(t *testing.T) {
	c := newCertFx(t)
	mk := func(typ domain.ActionType) string {
		a := &domain.CorporateAction{LegalEntityID: "le-1", Title: "act", ActionType: typ, EffectiveDate: "2026-03-01", CreatedBy: "creator"}
		if err := c.s.CreateAction(c.ctx, a); err != nil {
			t.Fatal(err)
		}
		return a.ActionID
	}
	gated := map[string]bool{"SHARE_ISSUANCE": true, "SHARE_BUYBACK": true, "DIVIDEND_DECLARATION": true}
	exec := func(id string, gr *store.CapTableGateRequest) error {
		ctx := c.ctx
		if gr != nil {
			ctx = store.WithCapTableGate(ctx, gr)
		}
		_, err := c.s.ExecuteAction(ctx, id, &domain.ExecuteCorporateActionRequest{ExecutedBy: "exec"})
		return err
	}
	enforce := func() *store.CapTableGateRequest {
		return &store.CapTableGateRequest{Enforce: true, ActionTypes: gated, Contain: noContainment}
	}

	// Enforcing, no certification: refused, nothing executed.
	id := mk(domain.ActionTypeShareIssuance)
	var ref *store.CapTableGateRefusal
	if err := exec(id, enforce()); !errors.As(err, &ref) || ref.Code() != domain.GateCodeRequired {
		t.Fatalf("no certification: %v", err)
	}
	if a, _ := c.s.GetAction(c.ctx, id); a.Status == domain.ActionStatusExecuted {
		t.Fatal("a refused action must not execute")
	}
	// Shadow: the same action goes ahead, the would-block is recorded.
	before := store.ShadowWouldBlockCount()
	sh := &store.CapTableGateRequest{Enforce: false, ActionTypes: gated, Contain: noContainment}
	if err := exec(id, sh); err != nil {
		t.Fatalf("shadow must never refuse: %v", err)
	}
	if sh.Result == nil || sh.Result.Usable || sh.Result.ReasonCodes[0] != domain.GateCodeRequired || store.ShadowWouldBlockCount() != before+1 {
		t.Fatalf("shadow result: %+v counter %d->%d", sh.Result, before, store.ShadowWouldBlockCount())
	}
	// No gate request at all (and a non-gated type): exactly as before.
	if err := exec(mk(domain.ActionTypeShareIssuance), nil); err != nil {
		t.Fatalf("ungated: %v", err)
	}
	nc := enforce()
	if err := exec(mk(domain.ActionTypeNameChange), nc); err != nil || nc.Result != nil {
		t.Fatalf("a non-gated type is not evaluated: %v %+v", err, nc.Result)
	}

	// A PROPOSED (not yet CERTIFIED) certification is refused with its status.
	prop := c.propose(t, "2026-03-01", "snapper", "maker")
	if err := exec(mk(domain.ActionTypeShareBuyback), enforce()); !errors.As(err, &ref) || ref.Code() != "cap_table_certification_proposed" {
		t.Fatalf("proposed: %v", err)
	}
	if _, err := c.s.DecideCertification(c.ctx, prop.CertificationID, "checker", true, approveReq("")); err != nil {
		t.Fatal(err)
	}
	// Certified and current: allowed, in both modes.
	gr := enforce()
	if err := exec(mk(domain.ActionTypeDividendDeclaration), gr); err != nil || gr.Result == nil || !gr.Result.Usable {
		t.Fatalf("certified: %v %+v", err, gr.Result)
	}
	// Max age: exactly the configured decision, no default invented.
	var decided time.Time
	_ = c.pool.QueryRow(context.Background(), `SELECT decided_at FROM cap_table_certifications WHERE certification_id = $1`, prop.CertificationID).Scan(&decided)
	aged := &store.CapTableGateRequest{Enforce: true, ActionTypes: gated, MaxAge: 24 * time.Hour, Contain: noContainment, Now: func() time.Time { return decided.Add(48 * time.Hour) }}
	if err := exec(mk(domain.ActionTypeShareIssuance), aged); !errors.As(err, &ref) || ref.Code() != domain.GateCodeExpired {
		t.Fatalf("expired: %v", err)
	}
	young := &store.CapTableGateRequest{Enforce: true, ActionTypes: gated, MaxAge: 24 * time.Hour, Contain: noContainment, Now: func() time.Time { return decided.Add(time.Hour) }}
	if err := exec(mk(domain.ActionTypeShareIssuance), young); err != nil {
		t.Fatalf("within max age: %v", err)
	}

	// Authorised quantity changes: stricter than snapshot drift. The gate recomputes, refuses, and records the invalidation
	// although it refused (self-healing), in the same transaction as the refusal.
	if _, err := c.pool.Exec(context.Background(), `UPDATE share_classes SET authorized_quantity = authorized_quantity + 1 WHERE share_class_id = $1`, c.class.ShareClassID); err != nil {
		t.Fatal(err)
	}
	cur, err := c.s.CurrentCertification(c.ctx, "le-1", "2026-03-01", 0)
	if err != nil || cur.Usable || cur.ReasonCodes[0] != domain.GateCodeStale || cur.Healed {
		t.Fatalf("the read-only check must report stale without writing: %+v %v", cur, err)
	}
	if c.status(t, prop.CertificationID) != "CERTIFIED" {
		t.Fatal("the read-only check must not write")
	}
	if err := exec(mk(domain.ActionTypeShareIssuance), enforce()); !errors.As(err, &ref) || ref.Code() != domain.GateCodeStale || !ref.Usable.Healed {
		t.Fatalf("stale: %v", err)
	}
	if c.status(t, prop.CertificationID) != "INVALIDATED" || c.eventCount(t, "cap_table_certification.invalidated") != 1 {
		t.Fatal("the gate must record the invalidation it found, although it refused")
	}
	if err := exec(mk(domain.ActionTypeShareIssuance), enforce()); !errors.As(err, &ref) || ref.Code() != "cap_table_certification_invalidated" {
		t.Fatalf("after healing: %v", err)
	}

	// Fail closed: when the check cannot be made, enforcing refuses (503 in the handler) and shadow lets the action through.
	if _, err := c.pool.Exec(context.Background(), `ALTER TABLE cap_table_certifications RENAME TO cap_table_certifications_x`); err != nil {
		t.Fatal(err)
	}
	var un *store.CapTableGateUnavailable
	if err := exec(mk(domain.ActionTypeShareIssuance), enforce()); !errors.As(err, &un) {
		t.Fatalf("enforcing must fail closed: %v", err)
	}
	shadowFail := &store.CapTableGateRequest{Enforce: false, ActionTypes: gated, Contain: noContainment}
	if err := exec(mk(domain.ActionTypeShareIssuance), shadowFail); err != nil || shadowFail.Err == nil {
		t.Fatalf("shadow must not block on an unavailable check: %v err=%v", err, shadowFail.Err)
	}
	if _, err := c.pool.Exec(context.Background(), `ALTER TABLE cap_table_certifications_x RENAME TO cap_table_certifications`); err != nil {
		t.Fatal(err)
	}
}

// An approval and an effect racing for the same ledger can never leave a CERTIFIED certification that is untrue.
func TestCertification_ApproveVersusEffectRace(t *testing.T) {
	c := newCertFx(t)
	for i := 0; i < 6; i++ {
		sn := c.snapshot(t, "2026-03-01", "snapper")
		cert, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{c.evidence(t)}, "maker")
		if err != nil {
			t.Fatalf("iteration %d submit: %v", i, err)
		}
		txn := c.proposeTxn(t, domain.ShareTxnIssue, 1, "", "holder", "2026-02-01")
		if _, err := c.s.ApproveShareTransaction(c.ctx, txn.TxnID, "approver"); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var approveErr, effectErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, approveErr = c.s.DecideCertification(c.ctx, cert.CertificationID, "checker", true, approveReq(""))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, effectErr = c.s.EffectShareTransaction(c.ctx, txn.TxnID, "secretary")
		}()
		close(start)
		wg.Wait()
		if effectErr != nil {
			t.Fatalf("iteration %d effect: %v", i, effectErr)
		}
		got := c.status(t, cert.CertificationID)
		switch {
		case approveErr == nil && got == "INVALIDATED": // approved first, then invalidated by the effect
		case errors.Is(approveErr, domain.ErrCertificationStale) && got == "PROPOSED": // effect first, approval refused
		default:
			t.Fatalf("iteration %d: approve=%v status=%s: a certification must never end CERTIFIED over a changed ledger", i, approveErr, got)
		}
	}
	if n := c.count(t, `SELECT count(*) FROM cap_table_certifications WHERE status = 'CERTIFIED'`); n != 0 {
		t.Fatalf("%d CERTIFIED certifications survived a ledger change", n)
	}
}

func TestCertification_ConcurrentSubmitsLeaveOneOpen(t *testing.T) {
	c := newCertFx(t)
	sn := c.snapshot(t, "2026-03-01", "snapper")
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		ev := c.evidence(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.s.SubmitCertification(c.ctx, sn.SnapshotID, []string{ev}, "maker")
			if err != nil && !errors.Is(err, domain.ErrCertificationOpen) {
				t.Errorf("submit: %v", err)
			}
		}()
	}
	wg.Wait()
	if n := c.count(t, `SELECT count(*) FROM cap_table_certifications WHERE status IN ('PROPOSED','CERTIFIED')`); n != 1 {
		t.Fatalf("open certifications = %d, want exactly 1", n)
	}
}

func TestCertification_DatabaseGuardsHoldWithoutTheStore(t *testing.T) {
	c := newCertFx(t)
	cert := c.certify(t, "2026-03-01")
	ctx := context.Background()
	exec := func(q string, args ...any) error { _, err := c.pool.Exec(ctx, q, args...); return err }
	// checker = maker, checker = snapshot certifier: refused by the CHECK even for a superuser.
	p := c.propose(t, "2026-03-02", "snapper", "maker")
	for _, who := range []string{"maker", "MAKER", "snapper"} {
		if err := exec(`UPDATE cap_table_certifications SET status='CERTIFIED', decided_by=$2, decided_at=now() WHERE certification_id=$1`, p.CertificationID, who); err == nil {
			t.Errorf("the database accepted %q as checker", who)
		}
	}
	for name, q := range map[string]string{
		"identity is immutable":    `UPDATE cap_table_certifications SET ledger_fingerprint='x' WHERE certification_id='%s'`,
		"scope is immutable":       `UPDATE cap_table_certifications SET scope_statement='everything' WHERE certification_id='%s'`,
		"CERTIFIED cannot go back": `UPDATE cap_table_certifications SET status='PROPOSED' WHERE certification_id='%s'`,
		"revoke needs a reason":    `UPDATE cap_table_certifications SET status='REVOKED', revoked_by='r', revoked_at=now() WHERE certification_id='%s'`,
		"delete":                   `DELETE FROM cap_table_certifications WHERE certification_id='%s'`,
		"decision is immutable":    `UPDATE cap_table_certifications SET decided_by='someone-else' WHERE certification_id='%s'`,
		"history is append-only":   `UPDATE cap_table_certification_history SET actor_id='x' WHERE certification_id='%s'`,
		"history delete":           `DELETE FROM cap_table_certification_history WHERE certification_id='%s'`,
		"evidence is append-only":  `UPDATE cap_table_certification_evidence SET document_check='VERIFIED' WHERE certification_id='%s'`,
		"evidence delete":          `DELETE FROM cap_table_certification_evidence WHERE certification_id='%s'`,
	} {
		if err := exec(strings.Replace(q, "%s", cert.CertificationID, 1)); err == nil {
			t.Errorf("%s: the database allowed it", name)
		}
	}
	// A new row starts PROPOSED at version 1 only.
	if err := exec(`INSERT INTO cap_table_certifications (certification_id, tenant_id, legal_entity_id, as_of, snapshot_id, snapshot_content_hash,
		snapshot_certified_by, ledger_fingerprint, status, scope_statement, submitted_by) SELECT 'ctc-x', tenant_id, legal_entity_id, '2026-09-09', snapshot_id,
		snapshot_content_hash, snapshot_certified_by, ledger_fingerprint, 'CERTIFIED', 's', 'maker' FROM cap_table_certifications LIMIT 1`); err == nil {
		t.Error("a row cannot be born CERTIFIED")
	}
	// The terminal state never moves.
	if _, err := c.s.RequestRevocation(c.ctx, cert.CertificationID, "revoker", "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.ApproveRevocation(c.ctx, cert.CertificationID, "approver", ""); err != nil {
		t.Fatal(err)
	}

	if err := exec(`UPDATE cap_table_certifications SET status='CERTIFIED' WHERE certification_id=$1`, cert.CertificationID); err == nil {
		t.Error("REVOKED must be terminal")
	}
	// The containment class is accepted by the constraint; an unknown one still is not.
	ins := `INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, purpose, requested_by, expires_at)
		VALUES ($1,'tenant-a','le-1',$2,'ten chars purpose',$3, now() + interval '1 day')`
	if err := exec(ins, "csw-a", "OWNERSHIP_SNAPSHOT_CERTIFICATION", "req"); err != nil {
		t.Errorf("OWNERSHIP_SNAPSHOT_CERTIFICATION: %v", err)
	}
	if err := exec(ins, "csw-b", "SOMETHING_ELSE", "req"); err == nil {
		t.Error("an unknown containment class must be refused")
	}
}

func TestCertification_RegistryCallbackNeverTouchesACertification(t *testing.T) {
	c := newCertFx(t)
	cert := c.certify(t, "2026-03-01")
	issue := c.run(t, domain.ShareTxnIssue, 7, "", "erin", "2026-05-05") // after the certified date: certification stays
	first, err := c.s.SubmitShareFiling(c.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "filer",
		domain.SubmitShareFilingRequest{Outcome: domain.FilingSubmitted, SubmittedOn: "2026-05-06", RegistryRef: "REG-9"})
	if err != nil {
		t.Fatal(err)
	}
	before := c.count(t, `SELECT count(*) FROM cap_table_certification_history`)
	cb := domain.RegistryCallback{CallbackID: "cb-l20", FilingID: first.FilingID, SubjectID: issue.TxnID, RegistryRef: "REG-9",
		TransportStatus: domain.TransportStatusReported, ReportedOutcome: "REJECTED", OccurredAt: "2026-05-07T09:00:00Z"}
	if _, _, err := c.s.RecordRegistryCallback(c.ctx, cb, "wl-registry", evDigest, "corr-l20"); err != nil {
		t.Fatal(err)
	}
	if got := c.status(t, cert.CertificationID); got != "CERTIFIED" {
		t.Fatalf("a registry callback changed a certification: %s", got)
	}
	if after := c.count(t, `SELECT count(*) FROM cap_table_certification_history`); after != before {
		t.Fatalf("a registry callback wrote certification history (%d -> %d)", before, after)
	}
	if n := c.eventCount(t, "cap_table_certification.invalidated"); n != 0 {
		t.Fatalf("a registry callback emitted %d invalidation events", n)
	}
}

func TestCertification_ExistingReadsAndLifecycleStayUngated(t *testing.T) {
	c := newCertFx(t) // no certification exists anywhere
	if _, err := c.s.CapTable(c.ctx, "le-1", "2026-03-01"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.ListSnapshots(c.ctx, "le-1"); err != nil {
		t.Fatal(err)
	}
	c.snapshot(t, "2026-03-01", "snapper")
	c.run(t, domain.ShareTxnIssue, 1, "", "zed", "2026-06-01")
	list, err := c.s.ListCertifications(c.ctx, "le-1")
	if err != nil || len(list) != 0 {
		t.Fatalf("list: %v %v", list, err)
	}
}

// Directive 083 C2 (Q13, decided 29 Dec 2026): a person who took a counted transaction into effect cannot
// certify the cap table (decided: taking effect only, registering does not count). Proposers, approvers and registrars are not excluded. Rejecting is not certifying.
func TestCertification_ExecutorOfCountedTransactionCannotCertify(t *testing.T) {
	c := newCertFx(t) // 600 issued on 2026-01-10: proposed and effected by "secretary", approved by "approver"
	reg := c.run(t, domain.ShareTxnTransfer, 100, "alice", "bob", "2026-02-10")
	if _, err := c.s.RegisterShareTransaction(c.ctx, reg.TxnID, "registrar", "reg-ref-1"); err != nil {
		t.Fatalf("register: %v", err)
	}
	// A later transaction, after the certification date, is not counted: its executor is not excluded.
	c.run(t, domain.ShareTxnIssue, 10, "", "carol", "2026-06-01")
	cert := c.propose(t, "2026-03-01", "snapper", "maker")

	for _, who := range []string{"secretary", "SECRETARY", " Secretary "} {
		if _, err := c.s.DecideCertification(c.ctx, cert.CertificationID, who, true, approveReq("")); !errors.Is(err, domain.ErrCertificationExecutor) {
			t.Errorf("executor %q must not certify: %v", who, err)
		}
	}
	if got := c.status(t, cert.CertificationID); got != "PROPOSED" {
		t.Fatalf("a refused approval must leave the certification PROPOSED, got %s", got)
	}
	// An executor may still reject: that is not certifying.
	rej := c.propose(t, "2026-03-02", "snapper", "maker")
	if out, err := c.s.DecideCertification(c.ctx, rej.CertificationID, "secretary", false, domain.DecideCertificationRequest{Reason: "not satisfied"}); err != nil || out.Status != domain.CertRejected {
		t.Fatalf("an executor may reject: %+v %v", out, err)
	}
	// Registrars are not excluded (executor means took effect only).
	if out, err := c.s.DecideCertification(c.ctx, cert.CertificationID, "registrar", true, approveReq("")); err != nil || out.Status != domain.CertCertified {
		t.Fatalf("a registrar of a counted transaction is not excluded: %+v %v", out, err)
	}
	// Approvers are not excluded either.
	cert2 := c.propose(t, "2026-03-03", "snapper", "maker")
	if out, err := c.s.DecideCertification(c.ctx, cert2.CertificationID, "approver", true, approveReq("")); err != nil || out.Status != domain.CertCertified {
		t.Fatalf("an approver of a counted transaction is not excluded: %+v %v", out, err)
	}
}

func TestCertification_ExecutorOfLaterTransactionIsNotExcluded(t *testing.T) {
	c := newCertFx(t)
	txn := c.shareFixture.propose(t, domain.ShareTxnIssue, 10, "", "carol", "2026-09-01")
	if _, err := c.s.ApproveShareTransaction(c.ctx, txn.TxnID, "approver"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.EffectShareTransaction(c.ctx, txn.TxnID, "latecomer"); err != nil {
		t.Fatal(err)
	}
	later := c.propose(t, "2026-03-01", "snapper", "maker")
	if out, err := c.s.DecideCertification(c.ctx, later.CertificationID, "latecomer", true, approveReq("")); err != nil || out.Status != domain.CertCertified {
		t.Fatalf("executing a transaction dated after the certification date does not exclude: %+v %v", out, err)
	}
}

// Q11 (decided 29 Dec 2026): what the vault said about the manifest at approval is kept in the append-only history and is
// shown on every later read. Without a lookup the label stays UNVERIFIED, with the reason.
func TestCertification_ManifestVaultAnswerIsRecordedAndRead(t *testing.T) {
	c := newCertFx(t)
	verified := approveReq("")
	verified.ManifestLookup = &domain.ManifestLookup{Check: domain.CheckVerified, Detail: map[string]interface{}{"vault_version_id": "v-1"}}
	p := c.propose(t, "2026-03-01", "snapper", "maker")
	out, err := c.s.DecideCertification(c.ctx, p.CertificationID, "checker", true, verified)
	if err != nil || out.ManifestCheck != domain.CheckVerified || out.ManifestCheckReason != "" {
		t.Fatalf("approve with a verified lookup: %+v %v", out, err)
	}
	got, err := c.s.GetCertification(c.ctx, p.CertificationID)
	if err != nil || got.ManifestCheck != domain.CheckVerified {
		t.Fatalf("a later read must show the recorded vault answer: %+v %v", got, err)
	}

	unverified := approveReq("")
	unverified.ManifestLookup = &domain.ManifestLookup{Check: domain.CheckNotChecked, Reason: domain.ReasonNoDigest}
	p2 := c.propose(t, "2026-03-02", "snapper", "maker")
	out2, err := c.s.DecideCertification(c.ctx, p2.CertificationID, "checker", true, unverified)
	if err != nil || out2.ManifestCheck != "UNVERIFIED" || out2.ManifestCheckReason != domain.ReasonNoDigest {
		t.Fatalf("approve with an unanswered lookup: %+v %v", out2, err)
	}
	got2, _ := c.s.GetCertification(c.ctx, p2.CertificationID)
	if got2 == nil || got2.ManifestCheck != "UNVERIFIED" || got2.ManifestCheckReason != domain.ReasonNoDigest {
		t.Fatalf("a later read must keep the reason: %+v", got2)
	}

	p3 := c.propose(t, "2026-03-03", "snapper", "maker")
	out3, err := c.s.DecideCertification(c.ctx, p3.CertificationID, "checker", true, approveReq(""))
	if err != nil || out3.ManifestCheck != "UNVERIFIED" || out3.ManifestCheckReason != "NOT_LOOKED_UP" {
		t.Fatalf("approve with no lookup at all: %+v %v", out3, err)
	}
}

// An executor whose only counted transaction is still EFFECTIVE (never registered) is excluded too: the exclusion covers
// every status the ledger fingerprint counts, not just REGISTERED.
func TestCertification_ExecutorOfAnEffectiveOnlyTransactionCannotCertify(t *testing.T) {
	c := newCertFx(t) // the 600 issued on 2026-01-10 was effected by "secretary" and stays EFFECTIVE
	txn := c.shareFixture.propose(t, domain.ShareTxnTransfer, 50, "alice", "bob", "2026-02-15")
	if _, err := c.s.ApproveShareTransaction(c.ctx, txn.TxnID, "approver"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.s.EffectShareTransaction(c.ctx, txn.TxnID, "junior"); err != nil {
		t.Fatal(err)
	}
	cert := c.propose(t, "2026-03-01", "snapper", "maker")
	if _, err := c.s.DecideCertification(c.ctx, cert.CertificationID, "junior", true, approveReq("")); !errors.Is(err, domain.ErrCertificationExecutor) {
		t.Fatalf("the executor of an EFFECTIVE (unregistered) transaction must not certify: %v", err)
	}
}
