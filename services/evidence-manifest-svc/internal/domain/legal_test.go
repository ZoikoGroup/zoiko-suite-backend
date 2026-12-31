package domain_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"zoiko.io/evidence-manifest-svc/internal/domain"
)

var now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func hexOf(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func baseReq() domain.CreateLegalManifestRequest {
	return domain.CreateLegalManifestRequest{
		TenantID: "t", LegalEntityID: "e", SubjectType: "CONTRACT_VERSION", SubjectID: "cv-1", Purpose: domain.PurposeAction,
		Signatures: []domain.LegalSignatureInput{{SignatureRef: "sig-1", SignedArtifactDigest: strings.Repeat("a", 64)}},
	}
}

func fieldOf(t *testing.T, err error) string {
	t.Helper()
	var inv *domain.LegalInvalidError
	require.True(t, errors.As(err, &inv), "want LegalInvalidError, got %v", err)
	require.ErrorIs(t, err, domain.ErrLegalInvalid)
	return inv.Field
}

func TestBuildLegalRecords_HeaderFirstAndDefaultsNotChecked(t *testing.T) {
	recs, err := domain.BuildLegalRecords(baseReq(), "p1", now)
	require.NoError(t, err)
	require.Len(t, recs, 2)
	require.Equal(t, domain.SourceLegalHeader, recs[0].SourceType)
	var sig domain.LegalSignatureSnapshot
	require.NoError(t, json.Unmarshal(recs[1].RecordSnapshot, &sig))
	require.Equal(t, domain.VerificationNotChecked, sig.Verification.Status, "no claim must never become VERIFIED")
	require.Equal(t, domain.BasisNone, sig.Verification.Basis)
}

func TestBuildLegalRecords_VerifiedNeedsSupport(t *testing.T) {
	r := baseReq()
	r.Signatures[0].Verification = domain.VerificationClaim{Status: domain.VerificationVerified}
	_, err := domain.BuildLegalRecords(r, "p1", now)
	require.Equal(t, "signatures[0].verification", fieldOf(t, err))

	at := now.Add(-time.Hour)
	r.Signatures[0].Verification = domain.VerificationClaim{Status: domain.VerificationVerified, VerifiedBy: "esign-svc", VerifiedAt: &at, EvidenceRef: "env-9"}
	recs, err := domain.BuildLegalRecords(r, "p1", now)
	require.NoError(t, err)
	var sig domain.LegalSignatureSnapshot
	require.NoError(t, json.Unmarshal(recs[1].RecordSnapshot, &sig))
	require.Equal(t, domain.VerificationVerified, sig.Verification.Status)
	require.Equal(t, domain.BasisSourceServiceAttest, sig.Verification.Basis, "attested, never presented as service-verified")
	require.Equal(t, "p1", sig.Verification.AttestedByPrincipal)
}

func TestBuildLegalRecords_SourceDigestRecomputed(t *testing.T) {
	content := []byte("the executed agreement")
	r := baseReq()
	r.SourceDigests = []domain.LegalSourceDigestInput{{Ref: "doc-1", DigestSHA256: strings.ToUpper(hexOf(content)),
		ContentB64: base64.StdEncoding.EncodeToString(content)}}
	recs, err := domain.BuildLegalRecords(r, "p1", now)
	require.NoError(t, err)
	var d domain.LegalSourceDigestSnapshot
	require.NoError(t, json.Unmarshal(recs[1].RecordSnapshot, &d))
	require.Equal(t, domain.VerificationVerified, d.Verification.Status)
	require.Equal(t, domain.BasisServiceRecomputed, d.Verification.Basis)
	require.Equal(t, hexOf(content), d.DigestSHA256, "digest is normalised to lower case")

	r.SourceDigests[0].ContentB64 = base64.StdEncoding.EncodeToString([]byte("tampered"))
	_, err = domain.BuildLegalRecords(r, "p1", now)
	require.Equal(t, "source_digests[0].digest_sha256", fieldOf(t, err))

	r.SourceDigests[0] = domain.LegalSourceDigestInput{Ref: "doc-1", DigestSHA256: hexOf(content)}
	recs, err = domain.BuildLegalRecords(r, "p1", now)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(recs[1].RecordSnapshot, &d))
	require.Equal(t, domain.VerificationNotChecked, d.Verification.Status, "a bare digest is asserted, not verified")
}

func TestBuildLegalRecords_Validation(t *testing.T) {
	future := now.Add(24 * time.Hour)
	past := now.Add(-time.Hour)
	for name, tc := range map[string]struct {
		mut   func(*domain.CreateLegalManifestRequest)
		field string
	}{
		"bad subject type":   {func(r *domain.CreateLegalManifestRequest) { r.SubjectType = "contract" }, "subject_type"},
		"missing subject id": {func(r *domain.CreateLegalManifestRequest) { r.SubjectID = "" }, "subject_id"},
		"bad purpose":        {func(r *domain.CreateLegalManifestRequest) { r.Purpose = "X" }, "purpose"},
		"no items":           {func(r *domain.CreateLegalManifestRequest) { r.Signatures = nil }, "items"},
		"short digest":       {func(r *domain.CreateLegalManifestRequest) { r.Signatures[0].SignedArtifactDigest = "abc" }, "signatures[0].signed_artifact_digest"},
		"export no expiry":   {func(r *domain.CreateLegalManifestRequest) { r.Purpose = domain.PurposeExport }, "access_expires_at"},
		"expiry in the past": {func(r *domain.CreateLegalManifestRequest) { r.AccessExpiresAt = &past }, "access_expires_at"},
		"export no digest": {func(r *domain.CreateLegalManifestRequest) {
			r.Purpose = domain.PurposeExport
			r.AccessExpiresAt = &future
		}, "source_digests"},
		"empty ack party": {func(r *domain.CreateLegalManifestRequest) {
			r.ExternalAcknowledgements = []domain.LegalExternalAckInput{{AckRef: "a"}}
		}, "external_acknowledgements[0].external_party"},
		"bad verify status": {func(r *domain.CreateLegalManifestRequest) { r.Signatures[0].Verification.Status = "MAYBE" }, "signatures[0].verification.status"},
		"target ref missing": {func(r *domain.CreateLegalManifestRequest) {
			r.TargetDomainRefs = []domain.LegalTargetRef{{Domain: "AUD"}}
		}, "target_domain_refs[0].ref_type"},
		"overlong ref": {func(r *domain.CreateLegalManifestRequest) { r.Signatures[0].SignatureRef = strings.Repeat("x", 201) }, "signatures[0].signature_ref"},
	} {
		t.Run(name, func(t *testing.T) {
			r := baseReq()
			tc.mut(&r)
			_, err := domain.BuildLegalRecords(r, "p", now)
			require.Equal(t, tc.field, fieldOf(t, err))
		})
	}
}

// seal builds a candidate exactly as the store would: records in order, checksum over them.
func seal(t *testing.T, r domain.CreateLegalManifestRequest) domain.LegalCandidate {
	t.Helper()
	recs, err := domain.BuildLegalRecords(r, "p", now)
	require.NoError(t, err)
	for i := range recs {
		recs[i].ManifestID = "m1"
	}
	sum := domain.ManifestChecksum(recs)
	st, sid, pu := r.SubjectType, r.SubjectID, string(r.Purpose)
	return domain.LegalCandidate{Records: recs, Manifest: domain.EvidenceManifest{ManifestID: "m1", Status: domain.StatusGenerated,
		ChecksumSHA256: &sum, SubjectType: &st, SubjectID: &sid, Purpose: &pu, AccessExpiresAt: r.AccessExpiresAt}}
}

func TestReadiness_T49_SignedArtifact(t *testing.T) {
	dig := strings.Repeat("a", 64)
	at := now.Add(-time.Hour)
	verified := domain.VerificationClaim{Status: domain.VerificationVerified, VerifiedBy: "esign", VerifiedAt: &at, EvidenceRef: "env"}
	q := domain.ReadinessQuery{SubjectType: "CONTRACT_VERSION", SubjectID: "cv-1", Purpose: domain.PurposeAction, SignedArtifactDigest: dig, RequireVerified: true}

	require.Equal(t, []string{domain.ReasonNoSealedManifest}, domain.EvaluateReadiness(q, nil, now).Reasons, "no manifest blocks")

	unverified := seal(t, baseReq())
	res := domain.EvaluateReadiness(q, []domain.LegalCandidate{unverified}, now)
	require.False(t, res.Ready)
	require.Equal(t, []string{domain.ReasonSignatureNotVerif}, res.Reasons)
	require.True(t, res.CoversSignedArtifactDigest)

	q2 := q
	q2.RequireVerified = false
	require.True(t, domain.EvaluateReadiness(q2, []domain.LegalCandidate{unverified}, now).Ready)

	r := baseReq()
	r.Signatures[0].Verification = verified
	good := seal(t, r)
	res = domain.EvaluateReadiness(q, []domain.LegalCandidate{good}, now)
	require.True(t, res.Ready, "%v", res.Reasons)
	require.True(t, res.SealValid)
	require.True(t, res.SignatureVerified)

	q3 := q
	q3.SignedArtifactDigest = strings.Repeat("b", 64)
	res = domain.EvaluateReadiness(q3, []domain.LegalCandidate{good}, now)
	require.Equal(t, []string{domain.ReasonSignedDigestMissing}, res.Reasons, "a manifest for another artifact does not cover this one")

	// Older failing candidate does not hide a newer passing one, and vice versa order.
	require.True(t, domain.EvaluateReadiness(q, []domain.LegalCandidate{unverified, good}, now).Ready)
}

func TestReadiness_SealTamperDetected(t *testing.T) {
	r := baseReq()
	c := seal(t, r)
	c.Records[1].RecordSnapshot = []byte(`{"signature_ref":"sig-1","signed_artifact_digest":"` + strings.Repeat("a", 64) + `","verification":{"status":"VERIFIED","basis":"SOURCE_SERVICE_ATTESTED"}}`)
	q := domain.ReadinessQuery{SubjectType: "CONTRACT_VERSION", SubjectID: "cv-1", Purpose: domain.PurposeAction, SignedArtifactDigest: strings.Repeat("a", 64), RequireVerified: true}
	res := domain.EvaluateReadiness(q, []domain.LegalCandidate{c}, now)
	require.False(t, res.Ready)
	require.False(t, res.SealValid)
	require.Equal(t, []string{domain.ReasonSealInvalid}, res.Reasons)
}

func TestReadiness_T50_Export(t *testing.T) {
	future := now.Add(48 * time.Hour)
	r := baseReq()
	r.Purpose = domain.PurposeExport
	r.AccessExpiresAt = &future
	r.SourceDigests = []domain.LegalSourceDigestInput{{Ref: "d", DigestSHA256: strings.Repeat("c", 64)}}
	c := seal(t, r)
	q := domain.ReadinessQuery{SubjectType: "CONTRACT_VERSION", SubjectID: "cv-1", Purpose: domain.PurposeExport, RequireVerified: true}
	require.True(t, domain.EvaluateReadiness(q, []domain.LegalCandidate{c}, now).Ready)

	res := domain.EvaluateReadiness(q, []domain.LegalCandidate{c}, future.Add(time.Second))
	require.Equal(t, []string{domain.ReasonAccessExpired}, res.Reasons, "an expired export is not releasable")

	// A manifest row without expiry/digest cannot be built through the API; simulate a
	// store row that lost them and make sure the gate still blocks.
	c.Manifest.AccessExpiresAt = nil
	res = domain.EvaluateReadiness(q, []domain.LegalCandidate{c}, now)
	require.Equal(t, []string{domain.ReasonAccessExpiryMissing}, res.Reasons)

	// ACTION without signature and without digest asked for
	noSig := baseReq()
	noSig.Signatures = nil
	noSig.Approvals = []domain.LegalApprovalInput{{ApprovalRef: "ap-1"}}
	qa := domain.ReadinessQuery{SubjectType: "CONTRACT_VERSION", SubjectID: "cv-1", Purpose: domain.PurposeAction, RequireVerified: true}
	require.Equal(t, []string{domain.ReasonNoSignature}, domain.EvaluateReadiness(qa, []domain.LegalCandidate{seal(t, noSig)}, now).Reasons)
}
