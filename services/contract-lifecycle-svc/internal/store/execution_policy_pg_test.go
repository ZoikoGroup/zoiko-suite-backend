package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL (see openTestPool). Every policy and jurisdiction below is SYNTHETIC test data and
// asserts nothing about any real law.

const (
	synthJuris = "ZZ"
	hashC      = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

// lastTestPool is the pool of the most recent openTestPool call, for helpers that have only a context.
var lastTestPool *pgxpool.Pool

// allowExec lets an existing provider-path test execute: it gives the contract a governing-law jurisdiction (if it has
// none) and seeds one APPROVED, synthetic PROVIDER_ESIGN policy [SIGNATURE] for its type. It is direct SQL, standing in
// for Legal having supplied and approved a policy.
func allowExec(t *testing.T, ctx context.Context, c *domain.Contract) {
	t.Helper()
	tenant := middleware.GetTenantID(ctx)
	pool := lastTestPool
	if _, err := execTenant(pool, tenant, `UPDATE contracts SET jurisdiction=COALESCE(jurisdiction,$2) WHERE contract_id=$1`, c.ContractID, synthJuris); err != nil {
		t.Fatalf("seed jurisdiction: %v", err)
	}
	var juris, ctype string
	if err := pool.QueryRow(context.Background(), `SELECT jurisdiction, contract_type FROM contracts WHERE contract_id=$1 AND tenant_id=$2`, c.ContractID, tenant).Scan(&juris, &ctype); err != nil {
		t.Fatalf("read contract: %v", err)
	}
	seedPolicy(t, pool, tenant, ctype, juris, "PROVIDER_ESIGN", []string{"SIGNATURE"}, "PLATFORM_SIGNER_AUTHORITY")
}

func seedPolicy(t *testing.T, pool *pgxpool.Pool, tenant, ctype, juris, form string, formalities []string, authority string) {
	t.Helper()
	alt, basis := []string{}, ""
	if form == "NO_SIGNATURE_PROFILE" {
		alt, basis = []string{"SYNTHETIC_EVIDENCE"}, "SYNTHETIC-BASIS"
	}
	id := "xpol-seed-" + uuid.NewString()
	if _, err := execTenant(pool, tenant, `
		INSERT INTO execution_policies (policy_id, tenant_id, policy_key, policy_version, contract_type, jurisdiction, execution_form,
			required_formalities, alternative_evidence_required, authority_requirement, profile_basis_ref, legal_source_ref, effective_from,
			status, authored_by, approved_by, approved_at)
		VALUES ($1,$2,$1,1,$3,$4,$5,$6,$7,$8,NULLIF($9,''),'SYNTHETIC-TEST','2000-01-01','APPROVED','seed-author','seed-approver',now())
		ON CONFLICT DO NOTHING`, id, tenant, ctype, juris, form, formalities, alt, authority, basis); err != nil {
		t.Fatalf("seed policy: %v", err)
	}
}

func approvedPolicy(t *testing.T, s *store.PgStore, ctx context.Context, form domain.ExecutionForm, formalities, alt []string, authority string) *domain.ExecutionPolicy {
	t.Helper()
	req := domain.CreateExecutionPolicyRequest{
		PolicyKey: "SYNTH-" + string(form) + "-" + uuid.NewString()[:8], ContractType: domain.ContractTypeVendor, Jurisdiction: synthJuris,
		ExecutionForm: form, RequiredFormalities: formalities, AlternativeEvidenceRequired: alt, AuthorityRequirement: authority,
		LegalSourceRef: "SYNTHETIC-COUNSEL-NOTE", EffectiveFrom: "2020-01-01",
	}
	if form == domain.FormNoSignatureProfile {
		req.ProfileBasisRef = "SYNTHETIC-APPROVED-PROFILE"
	}
	p, err := req.Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateExecutionPolicy(ctx, p, store.Audit{ActorID: "counsel-author"}); err != nil {
		t.Fatalf("create policy: %v", err)
	}
	out, err := s.ApproveExecutionPolicy(ctx, p.PolicyID, "ok", store.Audit{ActorID: "counsel-approver"})
	if err != nil {
		t.Fatalf("approve policy: %v", err)
	}
	return out
}

// approvedForExecution is a VENDOR contract governed by the synthetic jurisdiction, APPROVED (never sent for signature).
func approvedForExecution(t *testing.T, s *store.PgStore, ctx context.Context) *domain.Contract {
	t.Helper()
	c := newContract("le-us", "drafter-1")
	c.Jurisdiction = synthJuris
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	a, err := s.ApproveContract(ctx, c.ContractID, "dec-1", store.Audit{ActorID: "legal-lead-1"})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func wetInk(formalities ...string) *domain.ValidatedSubmission {
	var fs []domain.Formality
	for _, f := range formalities {
		fs = append(fs, domain.Formality(f))
	}
	return &domain.ValidatedSubmission{
		Form: domain.FormWetInkEvidence, ExecutedOn: "2026-02-03", Formalities: fs,
		Artefacts:   []domain.EvidenceArtefact{{Ref: "scan-1", SHA256: hashB, Kind: "SCAN", Check: "NOT_CHECKED"}},
		Signatories: []domain.Signatory{{Name: "Jo Synthetic", Capacity: "Director", Party: "COUNTERPARTY"}},
	}
}

func execErrCode(t *testing.T, err error) string {
	t.Helper()
	var ee *domain.ExecutionError
	if !errors.As(err, &ee) {
		t.Fatalf("want *domain.ExecutionError, got %v", err)
	}
	return ee.Code
}

func atVersion(ctx context.Context, v int64) context.Context {
	return store.WithExpectedVersion(ctx, v)
}

func TestExecEvidence_FullFlow_SubmitRejectResubmitAccept(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q11")
	submitter, reviewer, reviewer2 := store.Audit{ActorID: "clerk-1"}, store.Audit{ActorID: "counsel-2"}, store.Audit{ActorID: "counsel-3"}

	c := approvedForExecution(t, s, ctx)

	// No policy at all: verified execution is blocked.
	if _, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, wetInk("SIGNATURE", "WITNESS"), submitter); execErrCode(t, err) != domain.CodeExecutionPolicyRequired {
		t.Fatalf("no policy: %v", err)
	}
	pol := approvedPolicy(t, s, ctx, domain.FormWetInkEvidence, []string{"SIGNATURE", "WITNESS"}, nil, domain.AuthorityEvidencedCapacity)

	// A mandatory formality that is not evidenced is never waived.
	_, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, wetInk("SIGNATURE"), submitter)
	var ee *domain.ExecutionError
	if !errors.As(err, &ee) || ee.Code != domain.CodeExecutionFormalitiesUnmet || len(ee.Unmet) != 1 || ee.Unmet[0] != "WITNESS" {
		t.Fatalf("missing witness: %v", err)
	}
	// A form no policy permits for this type x jurisdiction.
	ext := wetInk("SIGNATURE", "WITNESS")
	ext.Form = domain.FormExternalESignEvidence
	if _, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, ext, submitter); execErrCode(t, err) != domain.CodeExecutionPolicyRequired {
		t.Fatalf("unpermitted form: %v", err)
	}

	cur, _ := s.GetContract(ctx, c.ContractID)
	// Stale expected_version -> version_conflict, nothing recorded.
	var vc *domain.VersionConflict
	if _, _, err := s.SubmitExecutionEvidence(atVersion(ctx, cur.RowVersion-1), c.ContractID, wetInk("SIGNATURE", "WITNESS"), submitter); !errors.As(err, &vc) || vc.Current != cur.RowVersion {
		t.Fatalf("stale version: %v", err)
	}
	sub, after, err := s.SubmitExecutionEvidence(atVersion(ctx, cur.RowVersion), c.ContractID, wetInk("SIGNATURE", "WITNESS"), submitter)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if sub.Status != domain.SubmissionSubmitted || sub.PolicyID != pol.PolicyID || sub.ContractVersion != cur.Version {
		t.Fatalf("submission: %+v", sub)
	}
	if after.RowVersion <= cur.RowVersion {
		t.Fatalf("submitting must move the contract's row_version: %d -> %d", cur.RowVersion, after.RowVersion)
	}
	got, _ := s.GetContract(ctx, c.ContractID)
	if got.Status != domain.ContractStatusApproved || got.ExecutedAt != nil || got.EffectiveAt != nil {
		t.Fatalf("EXECUTION_EVIDENCE_SUBMITTED must not execute the contract: %s executed=%v", got.Status, got.ExecutedAt)
	}
	if rec, _ := s.GetExecutionRecord(ctx, c.ContractID); rec != nil {
		t.Fatal("no execution record may exist before an accepted review")
	}
	// Only one submission awaits review.
	if _, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, wetInk("SIGNATURE", "WITNESS"), submitter); execErrCode(t, err) != domain.CodeSubmissionPending {
		t.Fatalf("second pending: %v", err)
	}

	// Independence: the submitter cannot review their own evidence.
	if _, _, err := s.ReviewExecutionEvidence(ctx, c.ContractID, sub.SubmissionID, "ACCEPT", "", submitter); execErrCode(t, err) != domain.CodeReviewerNotIndependent {
		t.Fatalf("self review: %v", err)
	}
	// A reviewer who is not the submitter but IS the submitter's name in another case is the same subject.
	if _, _, err := s.ReviewExecutionEvidence(ctx, c.ContractID, sub.SubmissionID, "ACCEPT", "", store.Audit{ActorID: "CLERK-1"}); execErrCode(t, err) != domain.CodeReviewerNotIndependent {
		t.Fatalf("case-insensitive self review: %v", err)
	}
	// REJECT needs a note.
	if _, _, err := s.ReviewExecutionEvidence(ctx, c.ContractID, sub.SubmissionID, "REJECT", " ", reviewer); execErrCode(t, err) != domain.CodeExecutionEvidenceInvalid {
		t.Fatalf("reject without note: %v", err)
	}
	cur, _ = s.GetContract(ctx, c.ContractID)
	rej, rc, err := s.ReviewExecutionEvidence(atVersion(ctx, cur.RowVersion), c.ContractID, sub.SubmissionID, "REJECT", "scan is illegible", reviewer)
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if rej.Status != domain.SubmissionRejected || rej.Review == nil || rej.Review.ReviewedBy != "counsel-2" || rc.Status != domain.ContractStatusApproved || rc.ExecutedAt != nil {
		t.Fatalf("a rejection must leave the contract unexecuted: %+v / %s", rej, rc.Status)
	}
	if _, _, err := s.ReviewExecutionEvidence(ctx, c.ContractID, sub.SubmissionID, "ACCEPT", "", reviewer2); execErrCode(t, err) != domain.CodeSubmissionNotPending {
		t.Fatalf("re-review: %v", err)
	}

	// Resubmit and accept; the history keeps both submissions and both reviews.
	cur, _ = s.GetContract(ctx, c.ContractID)
	sub2, _, err := s.SubmitExecutionEvidence(atVersion(ctx, cur.RowVersion), c.ContractID, wetInk("SIGNATURE", "WITNESS"), submitter)
	if err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	cur, _ = s.GetContract(ctx, c.ContractID)
	acc, done, err := s.ReviewExecutionEvidence(atVersion(ctx, cur.RowVersion), c.ContractID, sub2.SubmissionID, "ACCEPT", "", reviewer2)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if acc.Status != domain.SubmissionAccepted || done.ExecutedAt == nil || done.Status != domain.ContractStatusEffective {
		t.Fatalf("accept: %+v status=%s", acc, done.Status)
	}
	final, _ := s.GetContract(ctx, c.ContractID)
	// approved != signed != executed != effective: the provider signature dimension is untouched, effective_from is untouched.
	if final.SignatureStatus != domain.SignatureStatusNotRequested || final.EffectiveFrom != "2026-01-01" {
		t.Fatalf("signature_status=%s effective_from=%s must be unchanged", final.SignatureStatus, final.EffectiveFrom)
	}
	if final.ExecutionRecordedBy == nil || *final.ExecutionRecordedBy != "counsel-3" || final.SignedBy == nil || *final.SignedBy != "Jo Synthetic" {
		t.Fatalf("recorded_by / signed_by: %v %v", final.ExecutionRecordedBy, final.SignedBy)
	}
	rec, err := s.GetExecutionRecord(ctx, c.ContractID)
	if err != nil || rec == nil {
		t.Fatalf("record: %v %v", rec, err)
	}
	if rec.ExecutionMethod != domain.FormWetInkEvidence || rec.ReviewedBy != "counsel-3" || rec.SubmissionID != sub2.SubmissionID ||
		rec.PolicyID != pol.PolicyID || rec.ExecutionDateStated != "2026-02-03" || len(rec.EvidenceArtefacts) != 1 || rec.EvidenceArtefacts[0].SHA256 != hashB {
		t.Fatalf("provenance: %+v", rec)
	}
	subs, _ := s.ListExecutionSubmissions(ctx, c.ContractID)
	if len(subs) != 2 || subs[0].Status != domain.SubmissionRejected || subs[1].Status != domain.SubmissionAccepted || subs[0].Review == nil || subs[1].Review == nil {
		t.Fatalf("history: %+v", subs)
	}
	tr, _ := s.ListApprovalTrail(ctx, c.ContractID)
	if last := tr.Trail[len(tr.Trail)-1]; last.Event != domain.TrailExecuted {
		t.Fatalf("trail: %+v", tr.Trail)
	}

	// Events: submitted, rejected, submitted, accepted, plus the existing executed event.
	for evt, want := range map[string]int{"contract.execution_evidence.submitted": 2, "contract.execution_evidence.rejected": 1,
		"contract.execution_evidence.accepted": 1, "contract.executed": 1, "contract.execution_policy.drafted": 1, "contract.execution_policy.approved": 1} {
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE tenant_id='tenant-q11' AND event_type=$1`, evt).Scan(&n); err != nil || n != want {
			t.Errorf("%s: %d events, want %d (%v)", evt, n, want, err)
		}
	}

	// Append-only history, enforced by the database.
	for _, q := range []string{
		`UPDATE contract_execution_records SET recorded_by='x'`,
		`DELETE FROM contract_execution_records`,
		`UPDATE contract_execution_reviews SET note='x'`,
		`DELETE FROM contract_execution_reviews`,
		`UPDATE contract_execution_submissions SET note='rewritten'`,
		`UPDATE contract_execution_submissions SET status='EXECUTION_EVIDENCE_SUBMITTED'`,
		`DELETE FROM contract_execution_submissions`,
	} {
		if _, err := execTenant(pool, "tenant-q11", q); err == nil {
			t.Errorf("%q must be refused", q)
		}
	}
	// And the review trigger refuses a reviewer who is the submitter even through direct SQL.
	if _, err := execTenant(pool, "tenant-q11", `INSERT INTO contract_execution_reviews (review_id, tenant_id, submission_id, contract_id, decision, reviewed_by)
		SELECT 'x','tenant-q11',submission_id,contract_id,'ACCEPT',submitted_by FROM contract_execution_submissions LIMIT 1`); err == nil {
		t.Error("a self-review must be refused by the database")
	}
}

func TestExecEvidence_PlatformSignatoryAndNamedPrincipalsCannotReview(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q11")
	c := approvedForExecution(t, s, ctx)
	approvedPolicy(t, s, ctx, domain.FormExternalESignEvidence, []string{"SIGNATURE"}, nil, domain.AuthorityPlatformSigner)
	v := wetInk("SIGNATURE")
	v.Form = domain.FormExternalESignEvidence
	v.SignatoryPrincipalID = "signer-9"
	v.Signatories = append(v.Signatories, domain.Signatory{Name: "Own Signer", Capacity: "CFO", Party: "OWN_ENTITY", PrincipalID: "cfo-7"})
	sub, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, v, store.Audit{ActorID: "clerk-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"signer-9", "cfo-7"} {
		if _, _, err := s.ReviewExecutionEvidence(ctx, c.ContractID, sub.SubmissionID, "ACCEPT", "", store.Audit{ActorID: who}); execErrCode(t, err) != domain.CodeReviewerNotIndependent {
			t.Fatalf("%s must not review: %v", who, err)
		}
	}
	// A platform-signer policy with no named signatory is refused at submission.
	bad := wetInk("SIGNATURE")
	bad.Form = domain.FormExternalESignEvidence
	if err := bad.CheckAgainstPolicy(&domain.ExecutionPolicy{ExecutionForm: domain.FormExternalESignEvidence, EffectiveFrom: "2000-01-01",
		RequiredFormalities: []domain.Formality{domain.FormalitySignature}, AuthorityRequirement: domain.AuthorityPlatformSigner}); err == nil {
		t.Fatal("platform signer authority requires signatory_principal_id")
	}
}

func TestExecEvidence_PolicyRetiredAfterSubmission_BlocksAcceptance(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q11")
	c := approvedForExecution(t, s, ctx)
	pol := approvedPolicy(t, s, ctx, domain.FormWetInkEvidence, []string{"SIGNATURE"}, nil, domain.AuthorityEvidencedCapacity)
	sub, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, wetInk("SIGNATURE"), store.Audit{ActorID: "clerk-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetireExecutionPolicy(ctx, pol.PolicyID, "superseded by counsel", store.Audit{ActorID: "counsel-4"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReviewExecutionEvidence(ctx, c.ContractID, sub.SubmissionID, "ACCEPT", "", store.Audit{ActorID: "counsel-2"}); execErrCode(t, err) != domain.CodeExecutionPolicyRequired {
		t.Fatalf("retired policy: %v", err)
	}
	if got, _ := s.GetContract(ctx, c.ContractID); got.ExecutedAt != nil || got.Status != domain.ContractStatusApproved {
		t.Fatal("a blocked acceptance must not execute the contract")
	}
	// The submission is still reviewable (e.g. to REJECT it).
	if _, _, err := s.ReviewExecutionEvidence(ctx, c.ContractID, sub.SubmissionID, "REJECT", "policy retired", store.Audit{ActorID: "counsel-2"}); err != nil {
		t.Fatalf("reject after retirement: %v", err)
	}
}

func TestExecEvidence_NoSignatureProfile_NeedsItsAlternativeEvidence(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q11")
	c := approvedForExecution(t, s, ctx)
	approvedPolicy(t, s, ctx, domain.FormNoSignatureProfile, nil, []string{"SYNTH_ACCEPTANCE", "SYNTH_PERFORMANCE"}, domain.AuthorityEvidencedCapacity)
	v := wetInk()
	v.Form, v.Signatories = domain.FormNoSignatureProfile, nil
	v.AlternativeEvidence = []string{"SYNTH_ACCEPTANCE"}
	_, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, v, store.Audit{ActorID: "clerk-1"})
	var ee *domain.ExecutionError
	if !errors.As(err, &ee) || ee.Code != domain.CodeExecutionFormalitiesUnmet || len(ee.Unmet) != 1 || ee.Unmet[0] != "SYNTH_PERFORMANCE" {
		t.Fatalf("partial alternative evidence: %v", err)
	}
	v.AlternativeEvidence = []string{"SYNTH_ACCEPTANCE", "SYNTH_PERFORMANCE"}
	sub, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, v, store.Audit{ActorID: "clerk-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, done, err := s.ReviewExecutionEvidence(ctx, c.ContractID, sub.SubmissionID, "ACCEPT", "", store.Audit{ActorID: "counsel-2"}); err != nil || done.SignedBy != nil {
		t.Fatalf("no-signature accept: %v signed_by=%v", err, done)
	}
	if rec, _ := s.GetExecutionRecord(ctx, c.ContractID); rec == nil || rec.ExecutionMethod != domain.FormNoSignatureProfile {
		t.Fatalf("record: %+v", rec)
	}
}

func TestExecEvidence_SealedDigestMustMatch(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q11")
	c := newContract("le-us", "drafter-1")
	c.Jurisdiction = synthJuris
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"})
	if _, err := s.ApproveContractSealed(ctx, c.ContractID, "dec-1", "vault-1", hashA, store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatal(err)
	}
	approvedPolicy(t, s, ctx, domain.FormWetInkEvidence, []string{"SIGNATURE"}, nil, domain.AuthorityEvidencedCapacity)
	v := wetInk("SIGNATURE")
	if _, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, v, store.Audit{ActorID: "clerk-1"}); !errors.Is(err, domain.ErrDocumentDigestRequired) {
		t.Fatalf("no digest: %v", err)
	}
	v.DocumentHash = hashC
	if _, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, v, store.Audit{ActorID: "clerk-1"}); execErrCode(t, err) != "document_digest_changed" {
		t.Fatalf("other digest: %v", err)
	}
	v.DocumentHash = hashA
	if _, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, v, store.Audit{ActorID: "clerk-1"}); err != nil {
		t.Fatalf("approved digest: %v", err)
	}
}

func TestExecEvidence_JurisdictionGateAndUnapprovedContractBlock(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q11")
	approvedPolicy(t, s, ctx, domain.FormWetInkEvidence, []string{"SIGNATURE"}, nil, domain.AuthorityEvidencedCapacity)

	// An ENFORCED contract whose jurisdiction review is NOT_CHECKED cannot have execution evidence submitted.
	c := enforcedContract("drafter-1")
	c.Jurisdiction = synthJuris
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"})
	if _, err := s.ApproveContract(ctx, c.ContractID, "dec-1", store.Audit{ActorID: "lead-1"}); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, wetInk("SIGNATURE"), store.Audit{ActorID: "clerk-1"})
	if code := blockCode(t, err); code != domain.CodeJurisdictionNotCertified {
		t.Fatalf("jurisdiction: %q", code)
	}
	// A DRAFT contract: wrong status.
	d := newContract("le-us", "drafter-1")
	d.Jurisdiction = synthJuris
	if err := s.CreateContract(ctx, d, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SubmitExecutionEvidence(ctx, d.ContractID, wetInk("SIGNATURE"), store.Audit{ActorID: "clerk-1"}); !errors.Is(err, domain.ErrWrongLifecycleStatus) {
		t.Fatalf("draft: %v", err)
	}
	// An open deviation blocks.
	e := approvedForExecution(t, s, ctx)
	dv := &domain.Deviation{ContractID: e.ContractID, Description: "d", RiskLevel: domain.DeviationRiskMedium}
	if err := s.CreateDeviation(ctx, dv, store.Audit{ActorID: "lead-1"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SubmitExecutionEvidence(ctx, e.ContractID, wetInk("SIGNATURE"), store.Audit{ActorID: "clerk-1"}); !errors.Is(err, domain.ErrDeviationsUncleared) {
		t.Fatalf("deviation: %v", err)
	}
}

func TestExecPolicy_ProviderPath_NeedsPolicyAndNeverWaivesFormalities(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q11")
	au := store.Audit{ActorID: "legal-lead-1"}
	c := approvedForExecution(t, s, ctx)
	if _, err := s.SendForSignature(ctx, c.ContractID, au); err != nil {
		t.Fatal(err)
	}
	req := &domain.RecordExecutionRequest{SignedBy: "cp", SignatoryPrincipalID: "signer-1"}

	if _, err := s.RecordExecution(ctx, c.ContractID, req, au); execErrCode(t, err) != domain.CodeExecutionPolicyRequired {
		t.Fatalf("no policy: %v", err)
	}
	// A PROVIDER_ESIGN policy that also needs a notary cannot be satisfied by the provider path: not waived.
	notary := approvedPolicy(t, s, ctx, domain.FormProviderESign, []string{"SIGNATURE", "NOTARY"}, nil, domain.AuthorityPlatformSigner)
	_, err := s.RecordExecution(ctx, c.ContractID, req, au)
	var ee *domain.ExecutionError
	if !errors.As(err, &ee) || ee.Code != domain.CodeExecutionFormalitiesUnmet || len(ee.Unmet) != 1 || ee.Unmet[0] != "NOTARY" {
		t.Fatalf("notary: %v", err)
	}
	if got, _ := s.GetContract(ctx, c.ContractID); got.ExecutedAt != nil {
		t.Fatal("a blocked execution changed the contract")
	}
	if _, err := s.RetireExecutionPolicy(ctx, notary.PolicyID, "replace", store.Audit{ActorID: "counsel-4"}); err != nil {
		t.Fatal(err)
	}
	sig := approvedPolicy(t, s, ctx, domain.FormProviderESign, []string{"SIGNATURE"}, nil, domain.AuthorityPlatformSigner)
	done, err := s.RecordExecution(ctx, c.ContractID, req, au)
	if err != nil {
		t.Fatalf("with a satisfiable policy: %v", err)
	}
	if done.Status != domain.ContractStatusEffective || done.SignatureStatus != domain.SignatureStatusCompleted {
		t.Fatalf("provider path regressed: %s/%s", done.Status, done.SignatureStatus)
	}
	rec, _ := s.GetExecutionRecord(ctx, c.ContractID)
	if rec == nil || rec.ExecutionMethod != domain.FormProviderESign || rec.PolicyID != sig.PolicyID || rec.ReviewedBy != "" || rec.SubmissionID != "" {
		t.Fatalf("provider provenance: %+v", rec)
	}
}

func TestExecPolicy_Lifecycle_MakerChecker_Versioning_Immutability(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q11")
	author, approver := store.Audit{ActorID: "counsel-author"}, store.Audit{ActorID: "counsel-approver"}
	mk := func(key string) *domain.ExecutionPolicy {
		r := domain.CreateExecutionPolicyRequest{PolicyKey: key, ContractType: domain.ContractTypeNDA, Jurisdiction: "ZY", ExecutionForm: domain.FormWetInkEvidence,
			RequiredFormalities: []string{"SIGNATURE"}, AuthorityRequirement: domain.AuthorityEvidencedCapacity, LegalSourceRef: "SYNTH", EffectiveFrom: "2020-01-01"}
		p, err := r.Build()
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1 := mk("NDA-ZY")
	if err := s.CreateExecutionPolicy(ctx, p1, author); err != nil {
		t.Fatal(err)
	}
	if p1.PolicyVersion != 1 || p1.Status != domain.PolicyDraft || p1.AuthoredBy != "counsel-author" {
		t.Fatalf("draft: %+v", p1)
	}
	// A draft is not approved: it permits nothing.
	if ps, _ := s.ApprovedPoliciesFor(ctx, domain.ContractTypeNDA, "ZY"); len(ps) != 0 {
		t.Fatal("a DRAFT policy must permit nothing")
	}
	// Maker-checker: the author cannot approve (case-insensitively); stale versions conflict.
	if _, err := s.ApproveExecutionPolicy(ctx, p1.PolicyID, "", store.Audit{ActorID: "Counsel-Author"}); execErrCode(t, err) != domain.CodePolicySelfApproval {
		t.Fatalf("self approval: %v", err)
	}
	var vc *domain.VersionConflict
	if _, err := s.ApproveExecutionPolicy(atVersion(ctx, 99), p1.PolicyID, "", approver); !errors.As(err, &vc) || vc.Current != 1 {
		t.Fatalf("stale: %v", err)
	}
	a1, err := s.ApproveExecutionPolicy(atVersion(ctx, 1), p1.PolicyID, "reviewed", approver)
	if err != nil || a1.Status != domain.PolicyApproved || a1.ApprovedBy == nil || *a1.ApprovedBy != "counsel-approver" || a1.RowVersion <= 1 {
		t.Fatalf("approve: %+v %v", a1, err)
	}
	if _, err := s.ApproveExecutionPolicy(ctx, p1.PolicyID, "", approver); execErrCode(t, err) != domain.CodePolicyNotDecidable {
		t.Fatalf("approve twice: %v", err)
	}

	// Next version of the same key; a different triple under the same key is refused.
	p2 := mk("NDA-ZY")
	if err := s.CreateExecutionPolicy(ctx, p2, author); err != nil || p2.PolicyVersion != 2 {
		t.Fatalf("v2: %+v %v", p2, err)
	}
	other := mk("NDA-ZY")
	other.Jurisdiction = "ZX"
	if err := s.CreateExecutionPolicy(ctx, other, author); execErrCode(t, err) != domain.CodeExecutionPolicyInvalid {
		t.Fatalf("key reuse: %v", err)
	}
	// Approving v2 supersedes (retires) v1 in the same transaction: exactly one APPROVED remains.
	if _, err := s.ApproveExecutionPolicy(ctx, p2.PolicyID, "", approver); err != nil {
		t.Fatal(err)
	}
	old, _ := s.GetExecutionPolicy(ctx, p1.PolicyID)
	if old.Status != domain.PolicyRetired || old.RetirementReason == nil || !strings.Contains(*old.RetirementReason, p2.PolicyID) {
		t.Fatalf("v1 must be retired by v2: %+v", old)
	}
	if ps, _ := s.ApprovedPoliciesFor(ctx, domain.ContractTypeNDA, "ZY"); len(ps) != 1 || ps[0].PolicyID != p2.PolicyID {
		t.Fatalf("approved: %+v", ps)
	}
	// Retiring needs a reason and the current version.
	if _, err := s.RetireExecutionPolicy(ctx, p2.PolicyID, " ", approver); execErrCode(t, err) != domain.CodeExecutionPolicyInvalid {
		t.Fatalf("retire no reason: %v", err)
	}
	if _, err := s.RetireExecutionPolicy(atVersion(ctx, 1), p2.PolicyID, "x", approver); !errors.As(err, &vc) {
		t.Fatalf("retire stale: %v", err)
	}

	// Content is immutable and rows are never deleted - the database says so.
	for _, q := range []string{
		`UPDATE execution_policies SET required_formalities='{}' WHERE policy_id='` + p2.PolicyID + `'`,
		`UPDATE execution_policies SET jurisdiction='QQ' WHERE policy_id='` + p2.PolicyID + `'`,
		`UPDATE execution_policies SET status='DRAFT' WHERE policy_id='` + p2.PolicyID + `'`,
		`UPDATE execution_policies SET status='APPROVED' WHERE policy_id='` + p1.PolicyID + `'`,
		`DELETE FROM execution_policies`,
	} {
		if _, err := execTenant(pool, "tenant-q11", q); err == nil {
			t.Errorf("%q must be refused", q)
		}
	}
	// DB-level shape rules, independent of the service validation.
	for name, q := range map[string]string{
		"no-signature without basis": `INSERT INTO execution_policies (policy_id,tenant_id,policy_key,policy_version,contract_type,jurisdiction,execution_form,required_formalities,alternative_evidence_required,authority_requirement,legal_source_ref,effective_from,authored_by)
			VALUES ('x1','tenant-q11','K1',1,'NDA','ZY','NO_SIGNATURE_PROFILE','{}','{A}','EVIDENCED_CAPACITY','S','2020-01-01','a')`,
		"signed form without formalities": `INSERT INTO execution_policies (policy_id,tenant_id,policy_key,policy_version,contract_type,jurisdiction,execution_form,required_formalities,authority_requirement,legal_source_ref,effective_from,authored_by)
			VALUES ('x2','tenant-q11','K2',1,'NDA','ZY','WET_INK_EVIDENCE','{}','EVIDENCED_CAPACITY','S','2020-01-01','a')`,
		"unknown formality": `INSERT INTO execution_policies (policy_id,tenant_id,policy_key,policy_version,contract_type,jurisdiction,execution_form,required_formalities,authority_requirement,legal_source_ref,effective_from,authored_by)
			VALUES ('x3','tenant-q11','K3',1,'NDA','ZY','WET_INK_EVIDENCE','{FAX}','EVIDENCED_CAPACITY','S','2020-01-01','a')`,
		"approved by author": `INSERT INTO execution_policies (policy_id,tenant_id,policy_key,policy_version,contract_type,jurisdiction,execution_form,required_formalities,authority_requirement,legal_source_ref,effective_from,authored_by,status,approved_by,approved_at)
			VALUES ('x4','tenant-q11','K4',1,'NDA','ZY','WET_INK_EVIDENCE','{SIGNATURE}','EVIDENCED_CAPACITY','S','2020-01-01','a','APPROVED','a',now())`,
		"empty legal source": `INSERT INTO execution_policies (policy_id,tenant_id,policy_key,policy_version,contract_type,jurisdiction,execution_form,required_formalities,authority_requirement,legal_source_ref,effective_from,authored_by)
			VALUES ('x5','tenant-q11','K5',1,'NDA','ZY','WET_INK_EVIDENCE','{SIGNATURE}','EVIDENCED_CAPACITY',' ','2020-01-01','a')`,
	} {
		if _, err := execTenant(pool, "tenant-q11", q); err == nil {
			t.Errorf("%s: the database must refuse it", name)
		}
	}
}

func TestExecPolicy_TenantIsolation(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	a, b := tenantCtx("tenant-q11"), tenantCtx("tenant-q11-other")
	p := approvedPolicy(t, s, a, domain.FormWetInkEvidence, []string{"SIGNATURE"}, nil, domain.AuthorityEvidencedCapacity)
	if _, err := s.GetExecutionPolicy(b, p.PolicyID); !errors.Is(err, domain.ErrExecutionPolicyNotFound) {
		t.Fatalf("another tenant must not see the policy: %v", err)
	}
	if ps, _ := s.ApprovedPoliciesFor(b, domain.ContractTypeVendor, synthJuris); len(ps) != 0 {
		t.Fatal("another tenant's policy must not permit execution")
	}
	if _, err := s.ApproveExecutionPolicy(b, p.PolicyID, "", store.Audit{ActorID: "x"}); !errors.Is(err, domain.ErrExecutionPolicyNotFound) {
		t.Fatalf("cross-tenant approve: %v", err)
	}
	if ps, _ := s.ListExecutionPolicies(b, store.ExecutionPolicyFilter{}); len(ps) != 0 {
		t.Fatal("list leaked another tenant's policies")
	}
}
