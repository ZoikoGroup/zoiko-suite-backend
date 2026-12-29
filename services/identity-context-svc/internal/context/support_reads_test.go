package context_test

// Reads under a support grant (11 Dec 2026). A support agent whose session
// envelope carries an approved grant reads the subject's identity records:
// identity re-checks the grant on every request (so a revoke bites at once)
// and asks authorization-svc with the grant and the subject named.

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/events"
	"zoiko.io/identity-context-svc/internal/siem"
	"zoiko.io/identity-envelope/apicontract"
)

const (
	agentArjun   = "P-ARJUN"
	subjectPriya = "P-PRIYA"
	grantID      = "sup-1"
)

// grantAuthz: the agent holds no standing grants; everyone else holds all.
// Under a support grant it permits only grantID on subjectPriya.
type grantAuthz struct {
	mu      sync.Mutex
	support []string
}

func (a *grantAuthz) CheckAllowed(_ context.Context, principal, _, _, _ string) error {
	if principal == agentArjun {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

func (a *grantAuthz) CheckAllowedUnderSupport(_ context.Context, _, _, action, _, scID, subject string) error {
	a.mu.Lock()
	a.support = append(a.support, action+"|"+scID+"|"+subject)
	a.mu.Unlock()
	if scID == grantID && subject == subjectPriya {
		return nil
	}
	return domain.ErrAuthorizationDenied
}

type grantReads struct {
	fx     *mfaFixture
	store  *fakeSupportStore
	authz  *grantAuthz
	router chi.Router
}

func newGrantReads(t *testing.T) *grantReads {
	t.Helper()
	fx := newMFAFixture(t)
	for _, id := range []string{agentArjun, subjectPriya} {
		fx.store.principals[id] = &domain.Principal{PrincipalID: id, TenantID: mfaTenant,
			PrincipalType: domain.PrincipalTypeHuman, Status: domain.PrincipalStatusActive}
	}
	sup := newSupportFixture()
	now := time.Now().UTC()
	subject := subjectPriya
	sup.store.contexts[grantID] = &domain.SupportContext{
		SupportContextID: grantID, TenantID: mfaTenant, SupportPrincipalID: agentArjun, SubjectPrincipalID: &subject,
		ApproverPrincipalID: admin, RequestedByPrincipalID: subjectPriya, ApprovalStatus: domain.SupportApproved,
		GrantedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour), RecordVersion: 2,
	}
	signer, err := apicontract.NewCursorSigner([]byte("0123456789abcdef0123456789abcdef"))
	require.NoError(t, err)
	az := &grantAuthz{}
	publisher := events.NewPublisherWithSink(zap.NewNop(), "test-topic", noopSink{})
	siemClient := siem.New("", "identity-context-svc", zap.NewNop())
	r := chi.NewRouter()
	identityctx.RegisterRoutes(r, identityctx.NewHandler(nil, nil, nil, nil, az, zap.NewNop()).
		WithMFA(fx.svc).WithSupport(sup.build()).WithConsole(&fakeConsole{}, signer).
		WithContextCache(identityctx.NewContextCacheService(&fakeIngressWriter{n: 1}, &fakeTenantRevoker{}, publisher, siemClient, zap.NewNop())))
	return &grantReads{fx: fx, store: sup.store, authz: az, router: r}
}

// session returns a bearer for the agent, carrying the grant when withGrant.
func (g *grantReads) session(age time.Duration, withGrant bool) string {
	token := g.fx.session(agentArjun, age, true)
	if withGrant {
		id := grantID
		g.fx.envs[token].SupportContextID = &id
	}
	return token
}

func (g *grantReads) do(method, path, bearer string) int {
	return mfaDo(g.router, method, path, bearer, map[string]string{
		"X-Tenant-Id": mfaTenant, "X-Principal-Id": agentArjun, "X-Correlation-ID": "c-grant",
	}, map[string]any{}).Code
}

func TestReadUnderGrant_PassesSubjectAndGrant(t *testing.T) {
	g := newGrantReads(t)
	bearer := g.session(time.Minute, true)

	assert.Equal(t, http.StatusOK, g.do(http.MethodGet, "/v1/principals/"+subjectPriya+"/assurance-history", bearer))
	assert.Equal(t, http.StatusOK, g.do(http.MethodGet, "/v1/context/sessions?filter[principal_id]="+subjectPriya, bearer))
	assert.Equal(t, http.StatusOK, g.do(http.MethodGet, "/v1/authentication-events?filter[principal_id]="+subjectPriya, bearer))
	assert.Contains(t, g.authz.support, identityctx.IdentityPrincipalRead+"|"+grantID+"|"+subjectPriya)
	assert.Contains(t, g.authz.support, identityctx.IdentitySessionRead+"|"+grantID+"|"+subjectPriya)
	assert.Contains(t, g.authz.support, identityctx.IdentityAuthEventsRead+"|"+grantID+"|"+subjectPriya)
}

func TestReadUnderGrant_CacheRefreshNamesTheGrantsSubject(t *testing.T) {
	g := newGrantReads(t)
	assert.Equal(t, http.StatusOK, g.do(http.MethodPost, "/v1/context/cache/refresh", g.session(time.Minute, true)))
	assert.Contains(t, g.authz.support, identityctx.ActionRefreshContextCache+"|"+grantID+"|"+subjectPriya)
}

func TestReadUnderGrant_RevokedGrantRefused(t *testing.T) {
	g := newGrantReads(t)
	ended := time.Now().UTC()
	reason := identityctx.SupportEndedBySubject
	g.store.contexts[grantID].RevokedAt, g.store.contexts[grantID].RevocationReason = &ended, &reason

	w := mfaDo(g.router, http.MethodGet, "/v1/principals/"+subjectPriya+"/assurance-history", g.session(time.Minute, true),
		map[string]string{"X-Tenant-Id": mfaTenant, "X-Principal-Id": agentArjun, "X-Correlation-ID": "c"}, nil)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Contains(t, w.Body.String(), "support_context_ended", "identity refuses at once, without waiting for authorization-svc")
	assert.Empty(t, g.authz.support)
}

func TestReadUnderGrant_OtherSubjectRefused(t *testing.T) {
	g := newGrantReads(t)
	bearer := g.session(time.Minute, true)
	assert.Equal(t, http.StatusForbidden, g.do(http.MethodGet, "/v1/principals/"+admin+"/assurance-history", bearer),
		"the grant covers Priya only; anyone else is the agent's own standing access")
	for _, call := range g.authz.support {
		assert.NotContains(t, call, "|"+admin)
	}
}

func TestReadUnderGrant_ListWithoutPrincipalFilterRefused(t *testing.T) {
	g := newGrantReads(t)
	assert.Equal(t, http.StatusForbidden, g.do(http.MethodGet, "/v1/context/sessions", g.session(time.Minute, true)),
		"a list over everyone is not a read of the subject")
}

func TestReadWithoutGrant_Unchanged(t *testing.T) {
	g := newGrantReads(t)
	assert.Equal(t, http.StatusForbidden, g.do(http.MethodGet, "/v1/principals/"+subjectPriya+"/assurance-history", g.session(time.Minute, false)))
	assert.Equal(t, http.StatusForbidden, g.do(http.MethodGet, "/v1/principals/"+subjectPriya+"/assurance-history", ""))
	assert.Empty(t, g.authz.support, "no grant, no support question")
}
