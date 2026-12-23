package store_test

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// fakeVault stands in for a real document vault in tests only: documentRef -> what the object check found.
type fakeVault map[string]domain.ObjectCheck

func (f fakeVault) FetchAndDigest(_ context.Context, _, ref string) (domain.ObjectCheck, error) {
	return f[ref], nil // a missing key is a missing object
}

func otherDigest() string { return strings.Repeat("ab", 32) }

func grantedPermit(t *testing.T, s *store.PgStore, ctx context.Context) (*domain.Permit, string) {
	t.Helper()
	p := &domain.Permit{LegalEntityID: "le-1", PermitType: "OPERATING_PERMIT", Title: "Site", Authority: "City", JurisdictionID: "GB"}
	if err := s.CreatePermit(ctx, p, pm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordPermitIssue(ctx, p.PermitID, domain.RecordIssueRequest{PermitNo: "OP-7", IssuedOn: "2026-01-01", ValidFrom: "2026-01-01", ExpiresOn: "2027-01-01",
		EvidenceRef: "grant-doc", EvidenceDigest: q1Digest}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	ev, _ := s.ListPermitEvidence(ctx, p.PermitID)
	return p, ev[0].EvidenceID
}

func TestS8_VaultMismatchAndMissingObjectBlockCertification(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	v := domain.VerifyEvidenceRequest{Status: "VERIFIED"}
	for _, c := range []struct {
		name string
		obj  domain.ObjectCheck
		code string
	}{
		{"mismatch", domain.ObjectCheck{Found: true, ObjectVersion: "v1", RecomputedDigest: otherDigest()}, domain.CheckDigestMismatch},
		{"missing object", domain.ObjectCheck{}, domain.CheckObjectMissing},
		{"no version", domain.ObjectCheck{Found: true, RecomputedDigest: q1Digest}, domain.CheckNoVersion},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, evID := grantedPermit(t, s, ctx)
			s.WithObjectVerifier(fakeVault{"grant-doc": c.obj})
			rec, err := s.VerifyPermitEvidence(ctx, p.PermitID, evID, v, checker)
			var ce *domain.EvidenceCheckError
			if !errors.As(err, &ce) || ce.Code != c.code {
				t.Fatalf("want %s, got %v", c.code, err)
			}
			if rec == nil || rec.Status != "REJECTED" || rec.VaultDigest != "" {
				t.Fatalf("a failed check must be recorded as REJECTED with no vault digest: %+v", rec)
			}
			det, _ := s.GetPermitDetail(ctx, p.PermitID, "2026-06-01")
			if det.Assurance.EvidenceVerification != "REJECTED" || det.Assurance.ValidityEstablished {
				t.Fatalf("certification must be blocked: %+v", det.Assurance)
			}
		})
	}
}

func TestS8_TheDatabaseRefusesAVerifiedRowWithoutAVaultMatch(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p, evID := grantedPermit(t, s, ctx)
	if err := execTenant(t, pool, `INSERT INTO permit_evidence_verifications (verification_id, tenant_id, permit_id, evidence_id, status, verified_by)
		VALUES ('v1','tenant-a','`+p.PermitID+`','`+evID+`','VERIFIED','legal-9')`); err == nil {
		t.Fatal("database accepted VERIFIED with no vault version, digest or check result")
	}
	if err := execTenant(t, pool, `INSERT INTO permit_evidence_verifications (verification_id, tenant_id, permit_id, evidence_id, status, verified_by, vault_object_version, vault_digest, check_result)
		VALUES ('v2','tenant-a','`+p.PermitID+`','`+evID+`','VERIFIED','legal-9','v1','`+q1Digest+`','VERIFIED')`); err != nil {
		t.Fatalf("a complete vault check must be accepted: %v", err)
	}
}

func TestL14_AuthorityReferencesAreCapturedUnverifiedAndNeverProveGrant(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := &domain.Permit{LegalEntityID: "le-1", PermitType: "OPERATING_PERMIT", Title: "Site", Authority: "City", JurisdictionID: "GB"}
	if err := s.CreatePermit(ctx, p, pm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitPermitApplication(ctx, p.PermitID, domain.SubmitApplicationRequest{SubmissionRef: "SUB-1", SubmittedOn: "2026-02-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	req := domain.AuthorityReferenceRequest{IssuingAuthority: "City", ReferenceType: "SUBMISSION_REFERENCE", ReferenceValue: "SUB-1", JurisdictionID: "GB", ReferenceDate: "2026-02-01", EvidenceRef: "ack-doc"}
	ref, err := s.AddAuthorityReference(ctx, p.PermitID, req, "2026-06-01", pm)
	if err != nil || ref.ReferenceID == "" {
		t.Fatalf("record: %v", err)
	}
	other := req
	other.ReferenceType, other.ReferenceLabel, other.ReferenceValue = "OTHER", "Inspection slot no.", "X-9"
	if _, err := s.AddAuthorityReference(ctx, p.PermitID, other, "2026-06-01", pm); err != nil {
		t.Fatalf("OTHER with a label: %v", err)
	}
	wrongJ := req
	wrongJ.JurisdictionID = "FR"
	if _, err := s.AddAuthorityReference(ctx, p.PermitID, wrongJ, "2026-06-01", pm); !errors.Is(err, domain.ErrReferenceJurisdiction) {
		t.Fatalf("jurisdiction mismatch: %v", err)
	}
	list, _ := s.ListAuthorityReferences(ctx, p.PermitID)
	if len(list) != 2 || list[0].ReferenceType != "SUBMISSION_REFERENCE" || list[1].ReferenceLabel != "Inspection slot no." {
		t.Fatalf("list: %+v", list)
	}
	// recording a reference does not change the permit
	if got, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01"); got.Status != domain.PermitPending || got.PermitNo != "" {
		t.Fatalf("a reference changed the permit: %+v", got)
	}
	// the database holds the labels: append-only, never a grant, always unverified
	if err := execTenant(t, pool, `UPDATE permit_authority_references SET proves_grant = true`); err == nil {
		t.Fatal("references are append-only")
	}
	if err := execTenant(t, pool, `INSERT INTO permit_authority_references (reference_id, tenant_id, permit_id, issuing_authority, reference_type, reference_value, jurisdiction_id, reference_date, evidence_ref, recorded_by, proves_grant)
		VALUES ('r9','tenant-a','`+p.PermitID+`','City','PERMIT_NUMBER','N','GB','2026-01-01','e','u',true)`); err == nil {
		t.Fatal("database accepted a reference that proves a grant")
	}
	// the submission reference cannot be offered as the permit number, on issue or on correction
	_, err = s.RecordPermitIssue(ctx, p.PermitID, domain.RecordIssueRequest{PermitNo: "sub-1", IssuedOn: "2026-05-01", EvidenceRef: "d", EvidenceDigest: q1Digest}, "2026-06-01", pm)
	if !errors.Is(err, domain.ErrPermitSubmissionRefNotGrant) {
		t.Fatalf("issue with the submission reference as permit number: %v", err)
	}
	if got, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01"); got.Status != domain.PermitPending {
		t.Fatalf("a submission reference became a grant: %+v", got)
	}
}

// L16: an authority date observed without a pack is stored only as an authority fact (provenance: source, evidence,
// observed_on). No code path may write it into the permit's own dates, which drive deadlines and alerts. Only an
// approved, evidenced correction or variation (maker-checker) changes them.
func TestL16_ObservedAuthorityDatesNeverReachTheStoredOrCertifiedDeadlines(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p, _ := grantedPermit(t, s, ctx)
	if _, _, err := s.RecordAuthorityFact(ctx, p.PermitID, domain.AuthorityFactRequest{Field: "EXPIRES_ON", Value: "2030-01-01", Source: "regulator portal", EvidenceRef: "shot-1", ObservedOn: "2026-05-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RecordAuthorityFact(ctx, p.PermitID, domain.AuthorityFactRequest{Field: "EXPIRES_ON", Value: "2026-09-09", Source: "regulator letter", EvidenceRef: "letter-1"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetPermit(ctx, p.PermitID, "2026-06-01")
	if got.ExpiresOn != "2027-01-01" || got.ValidFrom != "2026-01-01" || got.IssuedOn != "2026-01-01" {
		t.Fatalf("an observed authority date reached the permit's own dates: %+v", got)
	}
	if got.VerificationStatus != "UNVERIFIED" {
		t.Fatalf("label: %+v", got)
	}
}

// Source guard: the fact-recording and conflict-resolution paths never write a permit date, whatever a later edit does.
func TestL16_FactPathsContainNoDateWrites(t *testing.T) {
	src, err := os.ReadFile("permit_lifecycle.go")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(src), "\r\n", "\n")
	for _, fn := range []string{"RecordAuthorityFact", "ResolvePermitConflict"} {
		i := strings.Index(text, "func (s *PgStore) "+fn+"(")
		if i < 0 {
			t.Fatalf("%s not found", fn)
		}
		rest := text[i+10:]
		end := regexp.MustCompile(`\n}\n`).FindStringIndex(rest)
		body := rest[:end[0]]
		for _, m := range regexp.MustCompile("(?s)UPDATE\\s+permits\\s+SET(.*?)`").FindAllStringSubmatch(body, -1) {
			set := strings.ToLower(m[1])
			for _, col := range []string{"expires_on", "issued_on", "valid_from", "renewal", "permit_no", "(^|[^_a-z])status\\s*="} {
				if regexp.MustCompile(col).MatchString(set) {
					t.Errorf("%s writes %q into the permit: %s", fn, col, m[0])
				}
			}
		}
		if strings.Contains(body, "permit_conditions") {
			t.Errorf("%s touches permit conditions (deadlines)", fn)
		}
	}
}
