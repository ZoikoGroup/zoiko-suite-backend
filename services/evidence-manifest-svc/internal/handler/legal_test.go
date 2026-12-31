package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/evidence-manifest-svc/internal/authz"
	"zoiko.io/evidence-manifest-svc/internal/domain"
	"zoiko.io/evidence-manifest-svc/internal/handler"
	svcmiddleware "zoiko.io/evidence-manifest-svc/internal/middleware"
)

// stubLegalStore seals like the real store: records in order, checksum over them.
type stubLegalStore struct {
	manifests []domain.LegalCandidate
	err       error
	keys      map[string]stubKeyed
}

type stubKeyed struct {
	hash string
	m    domain.EvidenceManifest
}

func (s *stubLegalStore) CompleteLegalManifest(ctx context.Context, m *domain.EvidenceManifest, records []domain.ManifestRecord, _ string) (*domain.EvidenceManifest, error) {
	if s.err != nil {
		return nil, s.err
	}
	if m.IdempotencyKey != "" {
		if prev, ok := s.keys[m.IdempotencyKey]; ok {
			if prev.hash != m.RequestHash {
				return nil, domain.ErrIdempotencyKeyConflict
			}
			out := prev.m
			out.Replayed = true
			return &out, nil
		}
	}
	m.ManifestID = "lm-1"
	m.Status = domain.StatusGenerated
	m.TenantID = svcmiddleware.TenantFromContext(ctx)
	sum := domain.ManifestChecksum(records)
	m.ChecksumSHA256 = &sum
	s.manifests = append(s.manifests, domain.LegalCandidate{Manifest: *m, Records: records})
	if m.IdempotencyKey != "" {
		if s.keys == nil {
			s.keys = map[string]stubKeyed{}
		}
		s.keys[m.IdempotencyKey] = stubKeyed{hash: m.RequestHash, m: *m}
	}
	return m, nil
}

func (s *stubLegalStore) ListLegalCandidates(ctx context.Context, entity, st, sid string, p domain.LegalPurpose, _ int) ([]domain.LegalCandidate, error) {
	if s.err != nil {
		return nil, s.err
	}
	var out []domain.LegalCandidate
	for _, c := range s.manifests {
		m := c.Manifest
		if m.TenantID == svcmiddleware.TenantFromContext(ctx) && m.LegalEntityID == entity && *m.SubjectType == st && *m.SubjectID == sid && *m.Purpose == string(p) {
			out = append(out, c)
		}
	}
	return out, nil
}

func legalRouter(t *testing.T, az handler.AuthzChecker, ls handler.LegalStore) chi.Router {
	t.Helper()
	gov, acc, wf, pub := scopeTestSources()
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(newStubStore(), gov, acc, wf, &stubWorkflowHistory{}, pub, az, zap.NewNop())
	if ls != nil {
		h.WithLegalStore(ls)
	}
	handler.RegisterRoutes(r, h)
	return r
}

func legalDo(r http.Handler, method, path string, body any, principal string) *httptest.ResponseRecorder {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", "t1")
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func legalBody() map[string]any {
	return map[string]any{
		"tenant_id": "t1", "legal_entity_id": "e1", "subject_type": "CONTRACT_VERSION", "subject_id": "cv-1", "purpose": "ACTION",
		"signatures": []map[string]any{{"signature_ref": "sig-1", "signed_artifact_digest": strings.Repeat("a", 64),
			"verification": map[string]any{"status": "VERIFIED", "verified_by": "esign-svc", "verified_at": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "evidence_ref": "env-1"}}},
	}
}

const readyPath = "/v1/legal-evidence-manifests/readiness?legal_entity_id=e1&subject_type=CONTRACT_VERSION&subject_id=cv-1"

func TestLegal_CreateThenReadiness(t *testing.T) {
	ls := &stubLegalStore{}
	az := &recordingAuthz{}
	r := legalRouter(t, az, ls)

	w := legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", legalBody(), "svc-legal")
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var m domain.EvidenceManifest
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m))
	require.Equal(t, domain.ScenarioLegalEvidence, m.ScenarioType)
	require.Equal(t, "svc-legal", m.RequestedBy)
	require.Equal(t, authzCall{"svc-legal", "e1", handler.EvidenceManifestGenerate}, az.calls[0])

	w = legalDo(r, http.MethodGet, readyPath+"&signed_artifact_digest="+strings.Repeat("A", 64), nil, "svc-legal")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var res domain.ReadinessResult
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
	require.True(t, res.Ready, "%v", res.Reasons)
	require.Equal(t, handler.EvidenceManifestRead, az.calls[len(az.calls)-1].action)

	// T49: another artifact digest is not covered.
	w = legalDo(r, http.MethodGet, readyPath+"&signed_artifact_digest="+strings.Repeat("b", 64), nil, "svc-legal")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
	require.False(t, res.Ready)
	require.Equal(t, []string{domain.ReasonSignedDigestMissing}, res.Reasons)

	// Different entity / subject: nothing sealed for it.
	w = legalDo(r, http.MethodGet, strings.Replace(readyPath, "legal_entity_id=e1", "legal_entity_id=e2", 1), nil, "svc-legal")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
	require.False(t, res.Ready)
	require.Equal(t, []string{domain.ReasonNoSealedManifest}, res.Reasons)

	// T50: matter export readiness has no EXPORT manifest.
	w = legalDo(r, http.MethodGet, readyPath+"&purpose=EXPORT", nil, "svc-legal")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
	require.False(t, res.Ready)
}

func TestLegal_Create_Refusals(t *testing.T) {
	ls := &stubLegalStore{}
	r := legalRouter(t, &stubAuthz{}, ls)

	require.Equal(t, http.StatusUnauthorized, legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", legalBody(), "").Code)

	b := legalBody()
	b["tenant_id"] = "other"
	require.Equal(t, http.StatusForbidden, legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", b, "p").Code)

	b = legalBody()
	b["purpose"] = "EXPORT" // no expiry, no digest (T50)
	w := legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", b, "p")
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "access_expires_at")

	b = legalBody()
	b["signatures"].([]map[string]any)[0]["verification"] = map[string]any{"status": "VERIFIED"}
	w = legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", b, "p")
	require.Equal(t, http.StatusBadRequest, w.Code, "an unsupported VERIFIED claim is refused")
	require.Empty(t, ls.manifests)

	ls.err = errors.New("db down")
	require.Equal(t, http.StatusServiceUnavailable, legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", legalBody(), "p").Code)
}

func TestLegal_AuthzFailClosed(t *testing.T) {
	ls := &stubLegalStore{}
	for _, tc := range []struct {
		err  error
		want int
	}{{authz.ErrAuthorizationDenied, 403}, {errors.New("unreachable"), 503}} {
		r := legalRouter(t, &stubAuthz{err: tc.err}, ls)
		require.Equal(t, tc.want, legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", legalBody(), "p").Code)
		require.Equal(t, tc.want, legalDo(r, http.MethodGet, readyPath, nil, "p").Code)
	}
	require.Empty(t, ls.manifests)
}

func TestLegal_NoStoreWired_503AndReadinessValidation(t *testing.T) {
	r := legalRouter(t, &stubAuthz{}, nil)
	require.Equal(t, http.StatusServiceUnavailable, legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", legalBody(), "p").Code)

	r = legalRouter(t, &stubAuthz{}, &stubLegalStore{})
	for _, q := range []string{
		"", "?legal_entity_id=e1", "?legal_entity_id=e1&subject_type=X1&subject_id=a&purpose=Z",
		"?legal_entity_id=e1&subject_type=X1&subject_id=a&signed_artifact_digest=zz",
		"?legal_entity_id=e1&subject_type=X1&subject_id=a&require_verified=maybe",
	} {
		require.Equal(t, http.StatusBadRequest, legalDo(r, http.MethodGet, "/v1/legal-evidence-manifests/readiness"+q, nil, "p").Code, q)
	}
}

func TestLegal_GenericGenerateRefusesLegalScenario(t *testing.T) {
	r := legalRouter(t, &stubAuthz{}, &stubLegalStore{})
	b := map[string]any{"tenant_id": "t1", "legal_entity_id": "e1", "scenario_type": "LEGAL_EVIDENCE", "governance_decision_ids": []string{"gd-1"}}
	require.Equal(t, http.StatusBadRequest, legalDo(r, http.MethodPost, "/v1/evidence-manifests", b, "p").Code)
}

func TestLegal_ExportDownloadHonoursAccessExpiry(t *testing.T) {
	st := newStubStore()
	gov, acc, wf, pub := scopeTestSources()
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(st, gov, acc, wf, &stubWorkflowHistory{}, pub, &stubAuthz{}, zap.NewNop()))

	exp := func(d time.Duration) *time.Time { x := time.Now().Add(d); return &x }
	pu, stp, sid := "EXPORT", "LEGAL_MATTER", "m-1"
	st.manifests["open"] = &domain.EvidenceManifest{ManifestID: "open", TenantID: "t1", LegalEntityID: "e1", ScenarioType: domain.ScenarioLegalEvidence,
		Status: domain.StatusGenerated, Purpose: &pu, SubjectType: &stp, SubjectID: &sid, AccessExpiresAt: exp(time.Hour)}
	st.manifests["closed"] = &domain.EvidenceManifest{ManifestID: "closed", TenantID: "t1", LegalEntityID: "e1", ScenarioType: domain.ScenarioLegalEvidence,
		Status: domain.StatusGenerated, Purpose: &pu, SubjectType: &stp, SubjectID: &sid, AccessExpiresAt: exp(-time.Hour)}

	require.Equal(t, http.StatusOK, legalDo(r, http.MethodGet, "/v1/evidence-manifests/open/download", nil, "p").Code)
	require.Equal(t, http.StatusGone, legalDo(r, http.MethodGet, "/v1/evidence-manifests/closed/download", nil, "p").Code)
	require.Equal(t, http.StatusOK, legalDo(r, http.MethodGet, "/v1/evidence-manifests/closed", nil, "p").Code, "reading metadata stays available")
}

func legalDoKey(r http.Handler, body any, key string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/v1/legal-evidence-manifests", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", "t1")
	req.Header.Set("X-Principal-Id", "svc-legal")
	req.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestLegal_Create_IdempotentReplay(t *testing.T) {
	ls := &stubLegalStore{}
	r := legalRouter(t, &stubAuthz{}, ls)

	w := legalDoKey(r, legalBody(), "key-1")
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	var first domain.EvidenceManifest
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &first))

	// Identical retry: 200, the stored manifest, nothing new sealed.
	w = legalDoKey(r, legalBody(), "key-1")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var again domain.EvidenceManifest
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &again))
	require.Equal(t, first.ManifestID, again.ManifestID)
	require.Equal(t, *first.ChecksumSHA256, *again.ChecksumSHA256)
	require.Len(t, ls.manifests, 1)

	// Same key, different request: 409, nothing sealed.
	b := legalBody()
	b["subject_id"] = "cv-2"
	w = legalDoKey(r, b, "key-1")
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "idempotency_key_conflict")
	require.Len(t, ls.manifests, 1)

	// A different key seals a new manifest; no key never replays.
	require.Equal(t, http.StatusCreated, legalDoKey(r, b, "key-2").Code)
	require.Equal(t, http.StatusCreated, legalDo(r, http.MethodPost, "/v1/legal-evidence-manifests", legalBody(), "svc-legal").Code)
	require.Len(t, ls.manifests, 3)

	// The key is bounded.
	require.Equal(t, http.StatusBadRequest, legalDoKey(r, legalBody(), strings.Repeat("k", 256)).Code)
}

func TestLegal_RequestHashIsStableAndRequestSensitive(t *testing.T) {
	a := domain.CreateLegalManifestRequest{TenantID: "t1", LegalEntityID: "e1", SubjectType: "LEGAL_MATTER", SubjectID: "m1", Purpose: domain.PurposeAction}
	b := a
	require.Equal(t, domain.LegalRequestHash(a), domain.LegalRequestHash(b))
	b.SubjectID = "m2"
	require.NotEqual(t, domain.LegalRequestHash(a), domain.LegalRequestHash(b))
}
