package handler_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/authorization-svc/internal/domain"
	"zoiko.io/authorization-svc/internal/handler"
	"zoiko.io/authorization-svc/internal/siem"
)

// /v1/authorize under an identity support grant (11 Dec 2026): the caller
// names the grant (support_context_id) and the person whose data the action
// touches (data_subject_id). The grant's support session grants reads on that
// person only, and the cache refresh; never anyone else, never another write.

const (
	grantOperator = "P-ARJUN"
	grantSubject  = "P-PRIYA"
	grantContext  = "sup-grant-1"
)

// grantStore finds sessions by the grant they were made from.
type grantStore struct {
	*stubStore
	byContext map[string]*domain.SupportSession
}

func (g *grantStore) FindSupportSessionByContextID(_ context.Context, id, _ string) (*domain.SupportSession, error) {
	if ss, ok := g.byContext[id]; ok {
		return ss, nil
	}
	return nil, domain.ErrSupportSessionNotFound
}

func newGrantStore(status string) *grantStore {
	return &grantStore{
		stubStore: &stubStore{rbacActions: []string{}, delegatedActions: []string{}},
		byContext: map[string]*domain.SupportSession{grantContext: {
			SessionID: "ss-grant-1", TenantID: testSupportTenantID, SupportOperatorID: grantOperator, TicketRef: "SR-1",
			Purpose: "CUSTOMER_TICKET", ReadOnly: false, AllowedActions: []string{"IDENTITY_CONTEXT_CACHE_REFRESH"},
			Status: status, TenantConsentObtained: true, ExpiresAt: time.Now().UTC().Add(time.Hour),
			SupportContextID: grantContext, SubjectPrincipalID: grantSubject,
		}},
	}
}

func authorizeUnderGrant(t *testing.T, s *grantStore, action, subject string) (string, string) {
	t.Helper()
	r := chi.NewRouter()
	handler.RegisterRoutes(r, handler.New(s, &stubPublisher{}, &stubValidator{}, siem.New("", "authorization-svc", zap.NewNop()),
		"platform-scope-entity", false, zap.NewNop()))
	body := `{"principal_id":"` + grantOperator + `","legal_entity_id":"` + testSupportLegalEntityID + `","action_type":"` + action +
		`","support_context_id":"` + grantContext + `","data_subject_id":"` + subject + `"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/authorize", bytes.NewBufferString(body))
	req.Header.Set("X-Tenant-Id", testSupportTenantID)
	req.Header.Set("X-Principal-Id", grantOperator)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	return decodeDecision(t, w)
}

func TestAuthorize_SupportGrant_ReadOnSubjectPermitted(t *testing.T) {
	outcome, basis := authorizeUnderGrant(t, newGrantStore(domain.SupportSessionStatusActive), "IDENTITY_PRINCIPAL_READ", grantSubject)
	if outcome != "GRANTED" {
		t.Fatalf("read of the grant's subject: %s (%s)", outcome, basis)
	}
	if want := "support:session=ss-grant-1:operator=" + grantOperator + ":ticket=SR-1"; basis != want {
		t.Errorf("basis = %s, want %s", basis, want)
	}
}

func TestSupportLayer_OtherSubjectNotGranted(t *testing.T) {
	outcome, basis := authorizeUnderGrant(t, newGrantStore(domain.SupportSessionStatusActive), "IDENTITY_PRINCIPAL_READ", "P-ADMIN")
	if outcome == "GRANTED" {
		t.Fatalf("the grant covers %s only, yet another person's read was granted (%s)", grantSubject, basis)
	}
	if outcome, _ := authorizeUnderGrant(t, newGrantStore(domain.SupportSessionStatusActive), "IDENTITY_PRINCIPAL_READ", ""); outcome == "GRANTED" {
		t.Fatal("a read naming nobody is not a read of the grant's subject")
	}
}

func TestAuthorize_SupportGrant_WriteDenied(t *testing.T) {
	outcome, basis := authorizeUnderGrant(t, newGrantStore(domain.SupportSessionStatusActive), "IDENTITY_SESSION_INVALIDATE", grantSubject)
	if outcome == "GRANTED" {
		t.Fatalf("a write the grant does not name was granted (%s)", basis)
	}
}

func TestAuthorize_SupportGrant_CacheRefreshPermitted(t *testing.T) {
	outcome, basis := authorizeUnderGrant(t, newGrantStore(domain.SupportSessionStatusActive), "IDENTITY_CONTEXT_CACHE_REFRESH", grantSubject)
	if outcome != "GRANTED" {
		t.Fatalf("the cache refresh is the one write a grant allows: %s (%s)", outcome, basis)
	}
}

func TestAuthorize_SupportGrant_RevokedNotGranted(t *testing.T) {
	outcome, basis := authorizeUnderGrant(t, newGrantStore(domain.SupportSessionStatusRevoked), "IDENTITY_PRINCIPAL_READ", grantSubject)
	if outcome == "GRANTED" {
		t.Fatalf("a revoked grant still granted (%s)", basis)
	}
}
