package store_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/evidence-manifest-svc/internal/domain"
	"zoiko.io/evidence-manifest-svc/internal/store"
)

func legalManifest(t *testing.T, s *store.PgStore, tenant, entity, subjectID string, purpose domain.LegalPurpose, expiry *time.Time, verified bool) *domain.EvidenceManifest {
	t.Helper()
	req := domain.CreateLegalManifestRequest{TenantID: tenant, LegalEntityID: entity, SubjectType: "LEGAL_MATTER", SubjectID: subjectID,
		Purpose: purpose, AccessExpiresAt: expiry,
		SourceDigests:    []domain.LegalSourceDigestInput{{Ref: "doc-1", DigestSHA256: strings.Repeat("d", 64)}},
		Signatures:       []domain.LegalSignatureInput{{SignatureRef: "sig-1", SignedArtifactDigest: strings.Repeat("a", 64)}},
		TargetDomainRefs: []domain.LegalTargetRef{{Domain: "DOCUMENT_VAULT", RefType: "DOCUMENT", RefID: "doc-9"}},
	}
	if verified {
		at := time.Now().Add(-time.Hour)
		req.Signatures[0].Verification = domain.VerificationClaim{Status: domain.VerificationVerified, VerifiedBy: "esign", VerifiedAt: &at, EvidenceRef: "env-1"}
	}
	recs, err := domain.BuildLegalRecords(req, "principal-1", time.Now())
	require.NoError(t, err)
	st, sid, pu := req.SubjectType, req.SubjectID, string(req.Purpose)
	m := &domain.EvidenceManifest{LegalEntityID: entity, RequestedBy: "principal-1", SubjectType: &st, SubjectID: &sid, Purpose: &pu, AccessExpiresAt: expiry}
	out, err := s.CompleteLegalManifest(tenantCtx(tenant), m, recs, "corr-legal")
	require.NoError(t, err)
	return out
}

func TestLegalStore_SealedVerifiableAndEvented(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool, zap.NewNop())
	exp := time.Now().Add(72 * time.Hour)
	m := legalManifest(t, s, testTenant, entityA, "matter-1", domain.PurposeExport, &exp, true)

	require.Equal(t, domain.StatusGenerated, m.Status)
	require.Equal(t, domain.ScenarioLegalEvidence, m.ScenarioType)
	require.NotNil(t, m.ChecksumSHA256)

	// The generic read path returns the manifest with its legal fields, and the
	// generic verify arithmetic (ManifestChecksum over ListRecords) holds.
	found, err := s.FindManifestByID(tenantCtx(testTenant), m.ManifestID)
	require.NoError(t, err)
	require.Equal(t, "matter-1", *found.SubjectID)
	require.Equal(t, "EXPORT", *found.Purpose)
	require.WithinDuration(t, exp, *found.AccessExpiresAt, time.Second)
	recs, err := s.ListRecords(tenantCtx(testTenant), m.ManifestID)
	require.NoError(t, err)
	require.Len(t, recs, 4, "header, digest, signature, target ref")
	require.Equal(t, *m.ChecksumSHA256, domain.ManifestChecksum(recs))

	listed, err := s.ListManifests(tenantCtx(testTenant), entityA, 10, 0)
	require.NoError(t, err)
	require.NotNil(t, listed[0].SubjectType)

	var evType, payload string
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT event_type, payload::text FROM outbox_events WHERE aggregate_id=$1`, m.ManifestID).Scan(&evType, &payload))
	require.Equal(t, "evidence.manifest.generated", evType)
	require.Contains(t, payload, `"scenario_type": "LEGAL_EVIDENCE"`)
	require.Contains(t, payload, `"subject_id": "matter-1"`)
}

func TestLegalStore_CandidatesAndReadinessEndToEnd(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool, zap.NewNop())
	exp := time.Now().Add(72 * time.Hour)
	legalManifest(t, s, testTenant, entityA, "matter-1", domain.PurposeExport, &exp, true)
	legalManifest(t, s, testTenant, entityA, "contract-1", domain.PurposeAction, nil, false)

	q := domain.ReadinessQuery{SubjectType: "LEGAL_MATTER", SubjectID: "matter-1", Purpose: domain.PurposeExport,
		SignedArtifactDigest: strings.Repeat("a", 64), RequireVerified: true}
	cands, err := s.ListLegalCandidates(tenantCtx(testTenant), entityA, q.SubjectType, q.SubjectID, q.Purpose, 20)
	require.NoError(t, err)
	require.Len(t, cands, 1)
	require.True(t, domain.EvaluateReadiness(q, cands, time.Now()).Ready)

	// Wrong purpose, wrong entity and wrong tenant find nothing.
	none, err := s.ListLegalCandidates(tenantCtx(testTenant), entityA, "LEGAL_MATTER", "matter-1", domain.PurposeAction, 20)
	require.NoError(t, err)
	require.Empty(t, none)
	none, err = s.ListLegalCandidates(tenantCtx(testTenant), "33333333-3333-3333-3333-333333333333", "LEGAL_MATTER", "matter-1", domain.PurposeExport, 20)
	require.NoError(t, err)
	require.Empty(t, none)
	none, err = s.ListLegalCandidates(tenantCtx(tenantB), entityA, "LEGAL_MATTER", "matter-1", domain.PurposeExport, 20)
	require.NoError(t, err)
	require.Empty(t, none, "RLS/tenant predicate: another tenant never sees the manifest")

	// Unverified signature with require_verified blocks.
	cands, err = s.ListLegalCandidates(tenantCtx(testTenant), entityA, "LEGAL_MATTER", "contract-1", domain.PurposeAction, 20)
	require.NoError(t, err)
	q2 := domain.ReadinessQuery{SubjectType: "LEGAL_MATTER", SubjectID: "contract-1", Purpose: domain.PurposeAction,
		SignedArtifactDigest: strings.Repeat("a", 64), RequireVerified: true}
	res := domain.EvaluateReadiness(q2, cands, time.Now())
	require.False(t, res.Ready)
	require.Equal(t, []string{domain.ReasonSignatureNotVerif}, res.Reasons)
}

func TestLegalStore_ImmutabilityAndShapeConstraints(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool, zap.NewNop())
	exp := time.Now().Add(time.Hour)
	m := legalManifest(t, s, testTenant, entityA, "matter-1", domain.PurposeExport, &exp, false)

	for name, q := range map[string]string{
		"extend access expiry": `UPDATE evidence_manifests SET access_expires_at = now() + interval '1 year' WHERE manifest_id = $1`,
		"change subject":       `UPDATE evidence_manifests SET subject_id = 'other' WHERE manifest_id = $1`,
		"change purpose":       `UPDATE evidence_manifests SET purpose = 'ACTION' WHERE manifest_id = $1`,
		"forge checksum":       `UPDATE evidence_manifests SET checksum_sha256 = 'forged' WHERE manifest_id = $1`,
		"delete":               `DELETE FROM evidence_manifests WHERE manifest_id = $1`,
	} {
		_, err := pool.Exec(context.Background(), q, m.ManifestID)
		require.Error(t, err, name)
	}
	for name, q := range map[string]string{
		"tamper record": `UPDATE manifest_records SET record_snapshot = '{}' WHERE manifest_id = $1`,
		"delete record": `DELETE FROM manifest_records WHERE manifest_id = $1`,
	} {
		_, err := pool.Exec(context.Background(), q, m.ManifestID)
		require.Error(t, err, name)
	}

	// Database shape check: an EXPORT with no expiry, or a legal manifest with no subject, cannot exist.
	_, err := pool.Exec(context.Background(), `INSERT INTO evidence_manifests (tenant_id, legal_entity_id, scenario_type, requested_by, status, subject_type, subject_id, purpose)
		VALUES ($1,$2,'LEGAL_EVIDENCE','p','PENDING','LEGAL_MATTER','m','EXPORT')`, testTenant, entityA)
	require.Error(t, err)
	_, err = pool.Exec(context.Background(), `INSERT INTO evidence_manifests (tenant_id, legal_entity_id, scenario_type, requested_by, status)
		VALUES ($1,$2,'LEGAL_EVIDENCE','p','PENDING')`, testTenant, entityA)
	require.Error(t, err)
	_, err = pool.Exec(context.Background(), `INSERT INTO evidence_manifests (tenant_id, legal_entity_id, scenario_type, requested_by, status, subject_type)
		VALUES ($1,$2,'AUDIT','p','PENDING','X')`, testTenant, entityA)
	require.Error(t, err, "a non-legal manifest carries no legal columns")
}

func keyedLegalManifest(t *testing.T, s *store.PgStore, tenant, entity, subjectID, key string) (*domain.EvidenceManifest, error) {
	t.Helper()
	req := domain.CreateLegalManifestRequest{TenantID: tenant, LegalEntityID: entity, SubjectType: "LEGAL_MATTER", SubjectID: subjectID,
		Purpose:          domain.PurposeAction,
		SourceDigests:    []domain.LegalSourceDigestInput{{Ref: "doc-1", DigestSHA256: strings.Repeat("d", 64)}},
		Signatures:       []domain.LegalSignatureInput{{SignatureRef: "sig-1", SignedArtifactDigest: strings.Repeat("a", 64)}},
		TargetDomainRefs: []domain.LegalTargetRef{{Domain: "DOCUMENT_VAULT", RefType: "DOCUMENT", RefID: "doc-9"}},
	}
	recs, err := domain.BuildLegalRecords(req, "principal-1", time.Now())
	require.NoError(t, err)
	st, sid, pu := req.SubjectType, req.SubjectID, string(req.Purpose)
	m := &domain.EvidenceManifest{LegalEntityID: entity, RequestedBy: "principal-1", SubjectType: &st, SubjectID: &sid, Purpose: &pu,
		IdempotencyKey: key, RequestHash: domain.LegalRequestHash(req)}
	return s.CompleteLegalManifest(tenantCtx(tenant), m, recs, "corr-idem")
}

func countManifestsAndEvents(t *testing.T, pool *pgxpool.Pool) (manifests, events int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM evidence_manifests`).Scan(&manifests))
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events`).Scan(&events))
	return
}

func TestLegalStore_IdempotentReplay(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool, zap.NewNop())

	first, err := keyedLegalManifest(t, s, testTenant, entityA, "matter-1", "key-1")
	require.NoError(t, err)
	require.False(t, first.Replayed)
	m0, e0 := countManifestsAndEvents(t, pool)
	require.Equal(t, 1, m0)

	// Identical replay: the same sealed manifest, no new manifest, no new event.
	again, err := keyedLegalManifest(t, s, testTenant, entityA, "matter-1", "key-1")
	require.NoError(t, err)
	require.True(t, again.Replayed)
	require.Equal(t, first.ManifestID, again.ManifestID)
	require.Equal(t, *first.ChecksumSHA256, *again.ChecksumSHA256)
	require.Equal(t, domain.StatusGenerated, again.Status)
	m1, e1 := countManifestsAndEvents(t, pool)
	require.Equal(t, m0, m1)
	require.Equal(t, e0, e1)

	// Same key, different request: conflict, nothing written.
	_, err = keyedLegalManifest(t, s, testTenant, entityA, "matter-2", "key-1")
	require.ErrorIs(t, err, domain.ErrIdempotencyKeyConflict)
	m2, e2 := countManifestsAndEvents(t, pool)
	require.Equal(t, m0, m2)
	require.Equal(t, e0, e2)

	// Another tenant may use the same key independently.
	const otherTenant = "33333333-3333-3333-3333-333333333333"
	other, err := keyedLegalManifest(t, s, otherTenant, entityA, "matter-1", "key-1")
	require.NoError(t, err)
	require.False(t, other.Replayed)
	require.NotEqual(t, first.ManifestID, other.ManifestID)

	// No key: every call seals a new manifest (unchanged behaviour).
	a, err := keyedLegalManifest(t, s, testTenant, entityA, "matter-1", "")
	require.NoError(t, err)
	b, err := keyedLegalManifest(t, s, testTenant, entityA, "matter-1", "")
	require.NoError(t, err)
	require.NotEqual(t, a.ManifestID, b.ManifestID)
}

func TestLegalStore_IdempotentConcurrentFirstCalls(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool, zap.NewNop())

	const n = 8
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m, err := keyedLegalManifest(t, s, testTenant, entityA, "matter-race", "key-race")
			errs[i] = err
			if m != nil {
				ids[i] = m.ManifestID
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		require.NoError(t, errs[i])
		require.Equal(t, ids[0], ids[i], "every racer resolves to the one manifest")
	}
	m, e := countManifestsAndEvents(t, pool)
	require.Equal(t, 1, m)
	require.Equal(t, 1, e)
}
