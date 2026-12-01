package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/audit-event-store-svc/internal/domain"
	"zoiko.io/audit-event-store-svc/internal/store"
)

func listArchivesAs(t *testing.T, s *store.FakeStore, tenantID, query string) (int, []domain.Archive) {
	t.Helper()
	req := withPrincipal(httptest.NewRequest(http.MethodGet, "/v1/archives"+query, nil))
	if tenantID != "" {
		req = withTenant(req, tenantID)
	}
	w := httptest.NewRecorder()
	setupTestRouter(t, s).ServeHTTP(w, req)
	var out []domain.Archive
	if w.Code == http.StatusOK {
		require.NoError(t, json.NewDecoder(w.Body).Decode(&out))
	}
	return w.Code, out
}

func TestListArchives_RequiresPrincipalAndTenant(t *testing.T) {
	s := store.NewFakeStore()

	noPrincipal := withTenant(httptest.NewRequest(http.MethodGet, "/v1/archives", nil), "tenant-1")
	w := httptest.NewRecorder()
	setupTestRouter(t, s).ServeHTTP(w, noPrincipal)
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// No tenant: fail closed, never an unscoped list.
	code, _ := listArchivesAs(t, s, "", "")
	assert.Equal(t, http.StatusUnauthorized, code)
}

func TestListArchives_EmptyIsAnEmptyListNotNull(t *testing.T) {
	s := store.NewFakeStore()
	req := withTenant(withPrincipal(httptest.NewRequest(http.MethodGet, "/v1/archives", nil)), "tenant-1")
	w := httptest.NewRecorder()
	setupTestRouter(t, s).ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `[]`, w.Body.String())
}

func TestListArchives_OnlyTheCallersTenant(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	for i := 1; i <= 3; i++ {
		seedTestEvent(t, s, "e"+string(rune('0'+i)), "x.y", "tenant-1", "le-1", "p", "c", `{}`)
	}
	mine := createArchiveFor(t, r, "tenant-1", 1, 3)
	other := createArchiveFor(t, r, "tenant-2", 1, 3)

	code, list := listArchivesAs(t, s, "tenant-1", "")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, list, 1)
	assert.Equal(t, mine, list[0].ArchiveID)
	assert.NotEqual(t, other, list[0].ArchiveID)
}

func TestListArchives_PagingAndBadParams(t *testing.T) {
	s := store.NewFakeStore()
	r := setupTestRouter(t, s)
	for i := 1; i <= 3; i++ {
		seedTestEvent(t, s, "e"+string(rune('0'+i)), "x.y", "tenant-1", "le-1", "p", "c", `{}`)
	}
	for i := 0; i < 3; i++ {
		createArchiveFor(t, r, "tenant-1", 1, 3)
	}

	_, first := listArchivesAs(t, s, "tenant-1", "?limit=2")
	assert.Len(t, first, 2)
	_, rest := listArchivesAs(t, s, "tenant-1", "?limit=2&offset=2")
	assert.Len(t, rest, 1)

	code, _ := listArchivesAs(t, s, "tenant-1", "?limit=0")
	assert.Equal(t, http.StatusBadRequest, code)
	code, _ = listArchivesAs(t, s, "tenant-1", "?offset=-1")
	assert.Equal(t, http.StatusBadRequest, code)
}
