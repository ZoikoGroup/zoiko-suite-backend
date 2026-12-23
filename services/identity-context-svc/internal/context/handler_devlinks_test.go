package context_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/lifecycle"
)

func getDevLink(t *testing.T, r chi.Router, principalID, purpose, tenantID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/dev/credential-links/"+principalID+"?purpose="+purpose, nil)
	if tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// Without WithDevCredentialLinks the route does not exist: no deployment that
// did not ask for it can be made to answer with a link.
func TestDevCredentialLinks_NotMountedByDefault(t *testing.T) {
	r := lifecycleRouter(nil, &permittingAuthz{})
	w := getDevLink(t, r, "p-1", "reset", "tenant-a")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.NotContains(t, w.Body.String(), "link")
}

// The route reads the development store by tenant, principal and purpose.
func TestDevCredentialLinks_ReadsTheStore(t *testing.T) {
	dev, err := lifecycle.NewDevNotifier("local")
	require.NoError(t, err)
	exp := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	require.NoError(t, dev.Notify(context.Background(), lifecycle.Notice{TenantID: "tenant-a", PrincipalID: "p-1",
		Intent: "identity.password.reset", Link: "http://app/reset-password?token=t1", ExpiresAt: exp}))
	require.NoError(t, dev.Notify(context.Background(), lifecycle.Notice{TenantID: "tenant-a", PrincipalID: "p-1",
		Intent: "identity.subject.activation", Link: "http://app/activate?token=a1", ExpiresAt: exp}))
	intents := map[string]string{domain.CredentialTokenReset: "identity.password.reset", domain.CredentialTokenActivation: "identity.subject.activation"}

	h := identityctx.NewHandler(nil, nil, nil, nil, &permittingAuthz{}, zap.NewNop()).
		WithDevCredentialLinks(func(tenantID, principalID, purpose string) (string, time.Time, bool) {
			n, ok := dev.Last(tenantID, principalID, intents[purpose])
			return n.Link, n.ExpiresAt, ok
		})
	r := chi.NewRouter()
	identityctx.RegisterRoutes(r, h)

	w := getDevLink(t, r, "p-1", "reset", "tenant-a")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Link      string    `json:"link"`
		ExpiresAt time.Time `json:"expires_at"`
		Purpose   string    `json:"purpose"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "http://app/reset-password?token=t1", body.Link)
	assert.Equal(t, domain.CredentialTokenReset, body.Purpose)
	assert.True(t, body.ExpiresAt.Equal(exp))

	w = getDevLink(t, r, "p-1", "activation", "tenant-a")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "activate?token=a1")

	// Another tenant's caller does not see tenant-a's links.
	assert.Equal(t, http.StatusNotFound, getDevLink(t, r, "p-1", "reset", "tenant-b").Code)
	// Nothing sent to this principal.
	assert.Equal(t, http.StatusNotFound, getDevLink(t, r, "p-2", "reset", "tenant-a").Code)
	// The purpose is one of the two.
	assert.Equal(t, http.StatusBadRequest, getDevLink(t, r, "p-1", "login", "tenant-a").Code)
	// The tenant is required.
	assert.Equal(t, http.StatusUnauthorized, getDevLink(t, r, "p-1", "reset", "").Code)
}
