//go:build integration

package store_test

// D3.1: a supersession request records the certificate it amends, the manifest's fingerprint and digest, whether the requester's
// expected fingerprint matched, and the evidence reference.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

func manifestFacts(t *testing.T, runID string) (cert, fp, sha string) {
	t.Helper()
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT certificate_id::text, protected_fingerprint, manifest_sha256
		FROM reconciliation_certificate_manifests WHERE run_id = $1`, runID).Scan(&cert, &fp, &sha))
	return
}

func TestSupersessionRequest_RecordsTheOldCertificateAsTheServiceReadIt(t *testing.T) {
	sc := certifiedRun(t)
	gs := governedStore()
	cert, fp, sha := manifestFacts(t, sc.run.RunID)

	// no expected fingerprint: recorded, but not marked as verified
	q, err := gs.RequestSupersession(context.Background(), sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	require.NotNil(t, q.OldCertificateID)
	require.Equal(t, cert, *q.OldCertificateID)
	require.Equal(t, fp, *q.OldFingerprint)
	require.Equal(t, sha, *q.OldManifestSHA256)
	require.False(t, q.ExpectedFingerprintVerified)
	require.Nil(t, q.EvidenceID)
}

func TestSupersessionRequest_ExpectedFingerprintIsVerifiedAndEvidenceKept(t *testing.T) {
	sc := certifiedRun(t)
	gs := governedStore()
	_, fp, _ := manifestFacts(t, sc.run.RunID)

	// a wrong fingerprint is refused and leaves no request
	bad := domain.WithSupersessionBasis(context.Background(), domain.SupersessionBasis{ExpectedFingerprint: "00" + fp[2:], EvidenceID: "ev-1"})
	_, err := gs.RequestSupersession(bad, sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionFingerprintMismatch)
	var n int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM run_supersession_requests WHERE run_id = $1`, sc.run.RunID).Scan(&n))
	require.Zero(t, n)

	// the right one (any case, padded) is accepted and recorded as verified, with the evidence reference
	ok := domain.WithSupersessionBasis(context.Background(), domain.SupersessionBasis{ExpectedFingerprint: "  " + upper(fp) + " ", EvidenceID: " ev-1 "})
	q, err := gs.RequestSupersession(ok, sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	require.True(t, q.ExpectedFingerprintVerified)
	require.Equal(t, "ev-1", *q.EvidenceID)
}

func upper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'f' {
			b[i] = c - 32
		}
	}
	return string(b)
}

func TestSupersessionRequest_OldCertificateFactsAreImmutableAndMustBeTheRunsOwn(t *testing.T) {
	sc := certifiedRun(t)
	gs := governedStore()
	q, err := gs.RequestSupersession(context.Background(), sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	ctx := context.Background()
	for _, set := range []string{"old_fingerprint = repeat('0', 64)", "old_manifest_sha256 = repeat('0', 64)", "expected_fingerprint_verified = TRUE", "evidence_id = 'swapped'"} {
		_, err := testPool.Exec(ctx, `UPDATE run_supersession_requests SET `+set+` WHERE request_id = $1`, q.RequestID)
		require.ErrorContains(t, err, "immutable", set)
	}
	// raw SQL cannot invent a request that names another certificate or a made-up fingerprint
	other := certifiedRun(t)
	ocert, _, _ := manifestFacts(t, other.run.RunID)
	_, err = testPool.Exec(ctx, `INSERT INTO run_supersession_requests (tenant_id, legal_entity_id, run_id, original_certifier, requested_by, reason, old_certificate_id)
		VALUES ($1, $2, $3, 'certifier-1', 'someone', 'x', $4::uuid)`, other.tenantID, other.leID, other.run.RunID, manifestFacts2(t, sc.run.RunID))
	require.ErrorContains(t, err, "certificate of the run being superseded")
	_, err = testPool.Exec(ctx, `INSERT INTO run_supersession_requests (tenant_id, legal_entity_id, run_id, original_certifier, requested_by, reason, old_certificate_id, old_fingerprint)
		VALUES ($1, $2, $3, 'certifier-1', 'someone', 'x', $4::uuid, repeat('a', 64))`, other.tenantID, other.leID, other.run.RunID, ocert)
	require.ErrorContains(t, err, "stored manifest")
}

func manifestFacts2(t *testing.T, runID string) string {
	c, _, _ := manifestFacts(t, runID)
	return c
}
