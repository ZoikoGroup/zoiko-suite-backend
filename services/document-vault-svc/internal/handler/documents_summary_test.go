package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/document-vault-svc/internal/authz"
	"zoiko.io/document-vault-svc/internal/domain"
)

func getSummary(t *testing.T, r http.Handler, path string) (*httptest.ResponseRecorder, domain.DocumentsSummary) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var out domain.DocumentsSummary
	if rec.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	}
	return rec, out
}

func TestDocumentsSummary_CountsOnlyTheRequestedLegalEntity(t *testing.T) {
	s := newStubStore()
	st := newTestStorage(t)
	seedDoc(t, s, "entity-1", st)
	seedDoc(t, s, "entity-1", st)
	seedDoc(t, s, "entity-2", st)
	r := newRouter(s, &stubResidency{}, st)

	rec, sum := getSummary(t, r, "/v1/documents/summary?legal_entity_id=entity-1")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 2, sum.Total)
	assert.Equal(t, 2, sum.VersionsTotal)
	assert.Equal(t, 2, sum.Unclassified, "documents with no confirmed classification are unclassified")
	assert.Equal(t, 0, sum.Declared)
}

func TestDocumentsSummary_EmptyEntityIsZeroesNotAnError(t *testing.T) {
	r := newRouter(newStubStore(), &stubResidency{}, newTestStorage(t))
	rec, sum := getSummary(t, r, "/v1/documents/summary?legal_entity_id=entity-9")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 0, sum.Total)
	assert.NotNil(t, sum.ByClassification, "an empty breakdown is [], never null")
	assert.NotNil(t, sum.ByStatus)
}

func TestDocumentsSummary_RequiresLegalEntity(t *testing.T) {
	r := newRouter(newStubStore(), &stubResidency{}, newTestStorage(t))
	rec, _ := getSummary(t, r, "/v1/documents/summary")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "legal_entity_id")
}

// "summary" must reach the summary route, never be read as a document id.
func TestDocumentsSummary_IsNotShadowedByTheDocumentIDRoute(t *testing.T) {
	r := newRouter(newStubStore(), &stubResidency{}, newTestStorage(t))
	rec, _ := getSummary(t, r, "/v1/documents/summary?legal_entity_id=entity-1")
	assert.NotEqual(t, http.StatusNotFound, rec.Code)
}

func TestDocumentsSummary_NeedsDocumentRead(t *testing.T) {
	az := &stubAuthz{denied: map[string]bool{testPrincipal + "|" + authz.ActionDocumentRead: true}}
	r := newRouterAuthz(newStubStore(), &stubResidency{}, newTestStorage(t), az)
	rec, _ := getSummary(t, r, "/v1/documents/summary?legal_entity_id=entity-1")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.True(t, az.called(testPrincipal, authz.ActionDocumentRead))
}

// An aggregate discloses no single document, so it must not write an access-log row.
func TestDocumentsSummary_WritesNoAccessLog(t *testing.T) {
	s := newStubStore()
	st := newTestStorage(t)
	seedDoc(t, s, "entity-1", st)
	r := newRouter(s, &stubResidency{}, st)
	before := len(s.accessLog)
	rec, _ := getSummary(t, r, "/v1/documents/summary?legal_entity_id=entity-1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, before, len(s.accessLog))
}
