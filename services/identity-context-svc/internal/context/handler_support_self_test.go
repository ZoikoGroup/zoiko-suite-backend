package context_test

// /v1/me/support-requests and /v1/me/support-agents (11 Dec 2026): the caller
// is always the verified envelope's principal, never a header.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/identity-envelope/apicontract"
	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/domain"
	"zoiko.io/identity-context-svc/internal/ratelimit"
	"zoiko.io/identity-context-svc/internal/store"
)

const supportHelper = "P-HELPER"

// supportAuthz: only principals in agents hold the support agent action; any
// action in deny is refused to everyone; everything else is allowed.
type supportAuthz struct {
	agents map[string]bool
	deny   map[string]bool
}

func (a supportAuthz) CheckAllowed(_ context.Context, principal, _, action, _ string) error {
	if action == identityctx.ActionSupportSessionWork {
		if a.agents[principal] {
			return nil
		}
		return domain.ErrAuthorizationDenied
	}
	if a.deny[action] {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// agentsConsole lists alice, admin and the helper as active humans.
type agentsConsole struct{ fakeConsole }

func (agentsConsole) ListPrincipalsPage(_ context.Context, _ string, f store.PrincipalListFilter, _, _ int) ([]store.PrincipalDetail, error) {
	var out []store.PrincipalDetail
	for _, id := range []string{alice, admin, supportHelper} {
		out = append(out, store.PrincipalDetail{Principal: domain.Principal{PrincipalID: id, DisplayName: id + " name",
			Email: id + "@example.com", Status: domain.PrincipalStatusActive, PrincipalType: domain.PrincipalTypeHuman}})
	}
	return out, nil
}

type meSupport struct {
	fx     *mfaFixture
	store  *fakeSupportStore
	router chi.Router
}

func newMeSupport(t *testing.T, az identityctx.AuthzChecker) *meSupport {
	t.Helper()
	fx := newMFAFixture(t)
	fx.store.principals[supportHelper] = &domain.Principal{PrincipalID: supportHelper, TenantID: mfaTenant,
		PrincipalType: domain.PrincipalTypeHuman, Status: domain.PrincipalStatusActive}
	sup := newSupportFixture()
	signer, err := apicontract.NewCursorSigner([]byte("0123456789abcdef0123456789abcdef"))
	require.NoError(t, err)
	r := chi.NewRouter()
	identityctx.RegisterRoutes(r, identityctx.NewHandler(nil, nil, nil, nil, az, zap.NewNop()).
		WithMFA(fx.svc).WithSupport(sup.build()).WithConsole(&agentsConsole{}, signer))
	return &meSupport{fx: fx, store: sup.store, router: r}
}

func agentsOnlyHelper() supportAuthz {
	return supportAuthz{agents: map[string]bool{supportHelper: true}}
}

func selfBody(helper string) map[string]any {
	return map[string]any{"support_principal_id": helper, "reason_code": "CUSTOMER_TICKET",
		"justification": "My profile details look wrong, please check them.", "ttl_seconds": 3600}
}

func (m *meSupport) create(t *testing.T, who string) map[string]any {
	t.Helper()
	w := mfaDo(m.router, http.MethodPost, "/v1/me/support-requests", m.fx.session(who, time.Minute, true), nil, selfBody(supportHelper))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return body
}

func TestMeSupport_CreateNeedsLiveEnvelope(t *testing.T) {
	m := newMeSupport(t, agentsOnlyHelper())
	w := mfaDo(m.router, http.MethodPost, "/v1/me/support-requests", "", map[string]string{"X-Principal-Id": alice}, selfBody(supportHelper))
	assert.Equal(t, http.StatusUnauthorized, w.Code, "a header is not an identity")
	assert.Empty(t, m.store.contexts)
}

func TestMeSupport_CreateRefusesIneligibleHelper(t *testing.T) {
	m := newMeSupport(t, agentsOnlyHelper())
	w := mfaDo(m.router, http.MethodPost, "/v1/me/support-requests", m.fx.session(alice, time.Minute, true), nil, selfBody(admin))
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	assert.Contains(t, w.Body.String(), "support_helper_not_eligible")

	w = mfaDo(m.router, http.MethodPost, "/v1/me/support-requests", m.fx.session(alice, 2*time.Minute, true), nil, selfBody(alice))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "support_helper_is_self")
	assert.Empty(t, m.store.contexts)
}

func TestMeSupport_CreateRecordsTheCallerAsSubject(t *testing.T) {
	m := newMeSupport(t, agentsOnlyHelper())
	body := m.create(t, alice)
	assert.Equal(t, alice, body["subject_principal_id"])
	assert.Equal(t, alice, body["requested_by_principal_id"])
	assert.Equal(t, supportHelper, body["support_principal_id"])
	assert.Equal(t, domain.SupportPendingApproval, body["approval_status"])
}

func TestMeSupport_ListShowsRole(t *testing.T) {
	m := newMeSupport(t, agentsOnlyHelper())
	created := m.create(t, alice)

	for who, role := range map[string]string{alice: "subject", supportHelper: "helper"} {
		w := mfaDo(m.router, http.MethodGet, "/v1/me/support-requests", m.fx.session(who, time.Minute, true), nil, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var list struct {
			Items []map[string]any `json:"items"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
		require.Len(t, list.Items, 1, who)
		assert.Equal(t, created["support_context_id"], list.Items[0]["support_context_id"])
		assert.Equal(t, role, list.Items[0]["my_role"], who)
	}
	w := mfaDo(m.router, http.MethodGet, "/v1/me/support-requests", m.fx.session(admin, time.Minute, true), nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"items":[]}`, w.Body.String())
}

func TestMeSupport_EndBySubject(t *testing.T) {
	m := newMeSupport(t, agentsOnlyHelper())
	id := m.create(t, alice)["support_context_id"].(string)

	w := mfaDo(m.router, http.MethodPost, "/v1/me/support-requests/"+id+"/end", m.fx.session(admin, time.Minute, true), nil, nil)
	assert.Equal(t, http.StatusNotFound, w.Code, "a stranger cannot end it, or learn it exists")
	assert.Nil(t, m.store.contexts[id].RevokedAt)

	w = mfaDo(m.router, http.MethodPost, "/v1/me/support-requests/"+id+"/end", m.fx.session(alice, time.Minute, true), nil, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"support_context_id":"`+id+`","ended":true}`, w.Body.String())
	require.NotNil(t, m.store.contexts[id].RevokedAt)
	assert.Equal(t, identityctx.SupportEndedBySubject, *m.store.contexts[id].RevocationReason)
}

func TestMeSupport_AgentsListsOnlyEligible(t *testing.T) {
	m := newMeSupport(t, supportAuthz{agents: map[string]bool{supportHelper: true, alice: true}})
	w := mfaDo(m.router, http.MethodGet, "/v1/me/support-agents", m.fx.session(alice, time.Minute, true), nil, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var list struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Items, 1, "only support agents, and never the caller")
	assert.Equal(t, supportHelper, list.Items[0]["principal_id"])
	assert.Equal(t, supportHelper+" name", list.Items[0]["display_name"])
}

func TestApprove_OpenApproverNeedsApprovePermission(t *testing.T) {
	deny := supportAuthz{agents: map[string]bool{supportHelper: true}, deny: map[string]bool{identityctx.ActionApproveSupportContext: true}}
	m := newMeSupport(t, deny)
	id := m.create(t, alice)["support_context_id"].(string)
	approve := func(r chi.Router) int {
		w := mfaDo(r, http.MethodPost, "/v1/context/support/"+id+"/approve", "", map[string]string{
			"X-Tenant-Id": mfaTenant, "X-Principal-Id": admin, "X-Correlation-ID": "c", "If-Match": `"v1"`,
		}, nil)
		return w.Code
	}
	assert.Equal(t, http.StatusForbidden, approve(m.router), "an open request still needs IDENTITY_SUPPORT_CONTEXT_APPROVE")
	assert.Equal(t, domain.SupportPendingApproval, m.store.contexts[id].ApprovalStatus)

	r := chi.NewRouter()
	sup := &supportFixture{store: m.store, sod: &clearSoD{}}
	identityctx.RegisterRoutes(r, identityctx.NewHandler(nil, nil, nil, nil, agentsOnlyHelper(), zap.NewNop()).WithSupport(sup.build()))
	assert.Equal(t, http.StatusOK, approve(r), "any authorised approver may approve an open request")
	assert.Equal(t, admin, m.store.contexts[id].ApproverPrincipalID)
}

// namesStore answers display names; every other PrincipalStore method is
// unused here (the embedded nil interface would panic if one were called).
type namesStore struct {
	identityctx.PrincipalStore
	names map[string]string
}

func (n namesStore) FindByID(_ context.Context, id, tenantID string) (*domain.Principal, error) {
	if name, ok := n.names[id]; ok {
		return &domain.Principal{PrincipalID: id, TenantID: tenantID, DisplayName: name}, nil
	}
	return nil, nil
}

// The agent cannot read people's names (no principal read), so the list says
// who asked and who helps.
func TestMeSupport_ListNamesTheSubjectAndHelper(t *testing.T) {
	fx := newMFAFixture(t)
	fx.store.principals[supportHelper] = &domain.Principal{PrincipalID: supportHelper, TenantID: mfaTenant,
		PrincipalType: domain.PrincipalTypeHuman, Status: domain.PrincipalStatusActive}
	sup := newSupportFixture()
	signer, err := apicontract.NewCursorSigner([]byte("0123456789abcdef0123456789abcdef"))
	require.NoError(t, err)
	r := chi.NewRouter()
	names := namesStore{names: map[string]string{alice: "Alice Person", supportHelper: "Helen Helper"}}
	identityctx.RegisterRoutes(r, identityctx.NewHandler(nil, nil, nil, names, agentsOnlyHelper(), zap.NewNop()).
		WithMFA(fx.svc).WithSupport(sup.build()).WithConsole(&agentsConsole{}, signer))
	m := &meSupport{fx: fx, store: sup.store, router: r}
	m.create(t, alice)

	w := mfaDo(r, http.MethodGet, "/v1/me/support-requests", fx.session(supportHelper, time.Minute, true), nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	var list struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	assert.Equal(t, "Alice Person", list.Items[0]["subject_name"])
	assert.Equal(t, "Helen Helper", list.Items[0]["helper_name"])
}

// Final review (11 Dec 2026): every self-service request streams a HIGH
// alert and lands in the approvers' queue, so asking is throttled like the
// other self-service routes.
func TestMeSupport_CreateIsThrottled(t *testing.T) {
	fx := newMFAFixture(t)
	fx.store.principals[supportHelper] = &domain.Principal{PrincipalID: supportHelper, TenantID: mfaTenant,
		PrincipalType: domain.PrincipalTypeHuman, Status: domain.PrincipalStatusActive}
	lim := ratelimit.New(ratelimit.NewMemoryCounter(), ratelimit.Limits{AttemptsPerIPPerMinute: 2,
		FailuresPerIP: 100, FailuresPerTenant: 100, FailureWindow: time.Minute}, nil)
	r := chi.NewRouter()
	identityctx.RegisterRoutes(r, identityctx.NewHandler(nil, nil, nil, nil, agentsOnlyHelper(), zap.NewNop()).
		WithMFA(fx.svc).WithSupport(newSupportFixture().build()).WithLoginThrottle(lim, nil))
	var last int
	for i := 0; i < 3; i++ {
		w := mfaDo(r, http.MethodPost, "/v1/me/support-requests", fx.session(alice, time.Duration(i+1)*time.Minute, true), nil, selfBody(supportHelper))
		last = w.Code
	}
	assert.Equal(t, http.StatusTooManyRequests, last)
}

// Final review: a helper whose support agent role was removed after the
// request is not approved into someone's records.
func TestApprove_SelfServiceHelperMustStillBeAnAgent(t *testing.T) {
	m := newMeSupport(t, agentsOnlyHelper())
	id := m.create(t, alice)["support_context_id"].(string)

	r := chi.NewRouter()
	sup := &supportFixture{store: m.store, sod: &clearSoD{}}
	identityctx.RegisterRoutes(r, identityctx.NewHandler(nil, nil, nil, nil, supportAuthz{agents: map[string]bool{}}, zap.NewNop()).WithSupport(sup.build()))
	w := mfaDo(r, http.MethodPost, "/v1/context/support/"+id+"/approve", "", map[string]string{
		"X-Tenant-Id": mfaTenant, "X-Principal-Id": admin, "X-Correlation-ID": "c", "If-Match": `"v1"`,
	}, nil)
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "support_helper_not_eligible")
	assert.Equal(t, domain.SupportPendingApproval, m.store.contexts[id].ApprovalStatus)
}
