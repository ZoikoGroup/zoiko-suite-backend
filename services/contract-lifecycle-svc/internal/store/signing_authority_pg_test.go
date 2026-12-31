package store_test

import (
	"context"
	"errors"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Runs only with TEST_DATABASE_URL. Profiles, limits and amounts are SYNTHETIC test data.

func i64p(v int64) *int64 { return &v }
func intp(v int) *int     { return &v }

func draftProfile(t *testing.T, s *store.PgStore, ctx context.Context, key, entity, currency string, single int64) *domain.SigningAuthorityProfile {
	t.Helper()
	p := &domain.SigningAuthorityProfile{ProfileKey: key, ContractType: domain.ContractTypeOther, LegalEntityID: entity, Currency: currency, MinorExponent: 2,
		AllowedCapacities: []string{"Director"}, SingleSignerLimitMinor: single, JointSignerLimitMinor: i64p(single * 5), JointMinSignatories: intp(2),
		LegalSourceRef: "SYNTH", EffectiveFrom: "2020-01-01"}
	if err := s.CreateSigningAuthorityProfile(ctx, p, store.Audit{ActorID: "counsel-author"}); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSigningAuthorityProfile_Lifecycle_MakerChecker_Immutability(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q7")
	approver := store.Audit{ActorID: "counsel-approver"}

	p1 := draftProfile(t, s, ctx, "SYNTH-LE1-EUR", "le-1", "EUR", 100000)
	if p1.ProfileVersion != 1 || p1.Status != domain.AuthorityProfileDraft {
		t.Fatalf("draft: %+v", p1)
	}
	if ps, _ := s.ApprovedAuthorityProfilesFor(ctx, "le-1", domain.ContractTypeOther); len(ps) != 0 {
		t.Fatal("a DRAFT profile must authorise nothing")
	}
	if _, err := s.ApproveSigningAuthorityProfile(ctx, p1.ProfileID, "", store.Audit{ActorID: "Counsel-Author"}); execErrCode(t, err) != domain.CodeAuthoritySelfApproval {
		t.Fatalf("self approval: %v", err)
	}
	var vc *domain.VersionConflict
	if _, err := s.ApproveSigningAuthorityProfile(atVersion(ctx, 99), p1.ProfileID, "", approver); !errors.As(err, &vc) {
		t.Fatalf("stale version: %v", err)
	}
	a1, err := s.ApproveSigningAuthorityProfile(atVersion(ctx, 1), p1.ProfileID, "reviewed", approver)
	if err != nil || a1.Status != domain.AuthorityProfileApproved || a1.RowVersion <= 1 {
		t.Fatalf("approve: %+v %v", a1, err)
	}

	// Content is immutable in the database itself.
	if _, err := execTenant(pool, "tenant-q7", `UPDATE signing_authority_profiles SET single_signer_limit_minor = 999999999 WHERE profile_id=$1`, p1.ProfileID); err == nil {
		t.Fatal("profile content must be immutable")
	}
	if _, err := execTenant(pool, "tenant-q7", `DELETE FROM signing_authority_profiles WHERE profile_id=$1`, p1.ProfileID); err == nil {
		t.Fatal("profiles are never deleted")
	}

	// A new version of the same key supersedes the approved one on approval; one APPROVED per entity x type x currency.
	p2 := draftProfile(t, s, ctx, "SYNTH-LE1-EUR", "le-1", "EUR", 50000)
	if p2.ProfileVersion != 2 {
		t.Fatalf("version: %d", p2.ProfileVersion)
	}
	if _, err := s.ApproveSigningAuthorityProfile(atVersion(ctx, 1), p2.ProfileID, "", approver); err != nil {
		t.Fatal(err)
	}
	ps, _ := s.ApprovedAuthorityProfilesFor(ctx, "le-1", domain.ContractTypeOther)
	if len(ps) != 1 || ps[0].ProfileID != p2.ProfileID || ps[0].SingleSignerLimitMinor != 50000 {
		t.Fatalf("approved set: %+v", ps)
	}
	old, _ := s.GetSigningAuthorityProfile(ctx, p1.ProfileID)
	if old.Status != domain.AuthorityProfileRetired {
		t.Fatalf("superseded profile: %s", old.Status)
	}

	// Another currency of the same entity is a separate profile; a key cannot change meaning.
	draftProfile(t, s, ctx, "SYNTH-LE1-USD", "le-1", "USD", 70000)
	bad := &domain.SigningAuthorityProfile{ProfileKey: "SYNTH-LE1-EUR", ContractType: domain.ContractTypeOther, LegalEntityID: "le-2", Currency: "EUR", MinorExponent: 2,
		AllowedCapacities: []string{"Director"}, SingleSignerLimitMinor: 1, LegalSourceRef: "SYNTH", EffectiveFrom: "2020-01-01"}
	if err := s.CreateSigningAuthorityProfile(ctx, bad, store.Audit{ActorID: "counsel-author"}); execErrCode(t, err) != domain.CodeAuthorityProfileInvalid {
		t.Fatalf("key reuse for another entity: %v", err)
	}

	// Retire needs a reason; an already RETIRED profile cannot be retired again.
	if _, err := s.RetireSigningAuthorityProfile(atVersion(ctx, 2), p2.ProfileID, " ", approver); execErrCode(t, err) != domain.CodeAuthorityProfileInvalid {
		t.Fatalf("retire without reason: %v", err)
	}
	cur, _ := s.GetSigningAuthorityProfile(ctx, p2.ProfileID)
	if _, err := s.RetireSigningAuthorityProfile(atVersion(ctx, cur.RowVersion), p2.ProfileID, "entity restructured", approver); err != nil {
		t.Fatal(err)
	}
	if ps, _ := s.ApprovedAuthorityProfilesFor(ctx, "le-1", domain.ContractTypeOther); len(ps) != 0 {
		t.Fatalf("a retired profile authorises nothing: %+v", ps)
	}
}

func TestSigningAuthorityProfile_TenantIsolation(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	p := draftProfile(t, s, tenantCtx("tenant-q7-a"), "SYNTH-ISO", "le-1", "EUR", 1)
	if _, err := s.GetSigningAuthorityProfile(tenantCtx("tenant-q7-b"), p.ProfileID); !errors.Is(err, domain.ErrAuthorityProfileNotFound) && execErrCode(t, err) != domain.CodeAuthorityProfileNotFound {
		t.Fatalf("another tenant must not see the profile: %v", err)
	}
}

func TestExecEvidence_AuthorityEvaluationAndBoardResolutionAreStoredAndImmutable(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-q7-ev")
	c := approvedForExecution(t, s, ctx)
	approvedPolicy(t, s, ctx, domain.FormWetInkEvidence, []string{"SIGNATURE", "WITNESS"}, nil, domain.AuthorityEvidencedCapacity)

	v := wetInk("SIGNATURE", "WITNESS")
	v.BoardResolutionRef = "BR-SYNTH-7"
	val := int64(123456)
	v.AuthorityEvaluation = &domain.AuthorityEvaluation{Status: domain.AuthoritySufficient, ProfileID: "sap-x", ProfileKey: "K", ProfileVersion: 3,
		ValueMinor: &val, Currency: "EUR", SigningCount: 2, Reasons: []string{}, DelegationChain: "NOT_CHECKED", BoardResolution: "STATED_NOT_VERIFIED"}
	sub, _, err := s.SubmitExecutionEvidence(ctx, c.ContractID, v, store.Audit{ActorID: "clerk-1"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetExecutionSubmission(ctx, c.ContractID, sub.SubmissionID)
	if err != nil {
		t.Fatal(err)
	}
	if got.BoardResolutionRef != "BR-SYNTH-7" || got.AuthorityEvaluation == nil || got.AuthorityEvaluation.ProfileID != "sap-x" ||
		got.AuthorityEvaluation.ValueMinor == nil || *got.AuthorityEvaluation.ValueMinor != 123456 || got.AuthorityEvaluation.BoardResolution != "STATED_NOT_VERIFIED" {
		t.Fatalf("stored: %+v", got)
	}
	if _, err := execTenant(pool, "tenant-q7-ev", `UPDATE contract_execution_submissions SET authority_evaluation = '{"status":"SUFFICIENT"}' WHERE submission_id=$1`, sub.SubmissionID); err == nil {
		t.Fatal("the stored evaluation is part of the immutable submission")
	}
}
