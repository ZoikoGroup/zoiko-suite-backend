package handler_test

// BR-04a handler tests: rule sets, versions, approval and pinning authorize the
// right action against the right entity, validate before touching the store,
// and map every domain outcome to a precise status. And no caller can reach
// the automatic-match identity: there is no route that records a match under a
// rule, and no body field that carries a method or an executing identity.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

type rulesStub struct {
	err     error
	calls   int
	created bool // BindMatchingRules: pinned now (true) or a replay (false)

	lastPrincipal string
	lastReq       any
	lastSetID     string
	lastVersion   int64
	set           domain.MatchingRuleSet
}

func (s *rulesStub) CreateMatchingRuleSet(_ context.Context, _, principal, _ string, req domain.CreateMatchingRuleSetRequest) (*domain.MatchingRuleSet, *domain.MatchingRuleVersion, error) {
	s.calls++
	s.lastPrincipal, s.lastReq = principal, req
	if s.err != nil {
		return nil, nil, s.err
	}
	set := domain.MatchingRuleSet{RuleSetID: "set-1", LegalEntityID: req.LegalEntityID, Name: req.Name, LatestVersion: 1}
	return &set, &domain.MatchingRuleVersion{RuleVersionID: "ver-1", RuleSetID: "set-1", Version: 1, Status: "DRAFT"}, nil
}

func (s *rulesStub) CreateMatchingRuleVersion(_ context.Context, _, setID, principal, _ string, req domain.CreateMatchingRuleVersionRequest) (*domain.MatchingRuleVersion, error) {
	s.calls++
	s.lastPrincipal, s.lastReq, s.lastSetID = principal, req, setID
	if s.err != nil {
		return nil, s.err
	}
	return &domain.MatchingRuleVersion{RuleVersionID: "ver-2", RuleSetID: setID, Version: *req.BasedOnVersion + 1, Status: "DRAFT"}, nil
}

func (s *rulesStub) ApproveMatchingRuleVersion(_ context.Context, _, setID string, version int64, principal, _ string) (*domain.MatchingRuleVersion, error) {
	s.calls++
	s.lastPrincipal, s.lastSetID, s.lastVersion = principal, setID, version
	if s.err != nil {
		return nil, s.err
	}
	return &domain.MatchingRuleVersion{RuleVersionID: "ver-1", RuleSetID: setID, Version: version, Status: "APPROVED"}, nil
}

func (s *rulesStub) GetMatchingRuleSet(_ context.Context, _, setID string) (*domain.MatchingRuleSet, []domain.MatchingRuleVersion, error) {
	s.calls++
	if s.err != nil {
		return nil, nil, s.err
	}
	set := s.set
	if set.RuleSetID == "" {
		set = domain.MatchingRuleSet{RuleSetID: setID, LegalEntityID: "e-set"}
	}
	return &set, []domain.MatchingRuleVersion{{RuleVersionID: "ver-1", Version: 1}}, nil
}

func (s *rulesStub) BindMatchingRules(_ context.Context, _, runID, principal, _ string, req domain.BindMatchingRulesRequest) (*domain.RunMatchingPin, bool, error) {
	s.calls++
	s.lastPrincipal, s.lastReq = principal, req
	if s.err != nil {
		return nil, false, s.err
	}
	return &domain.RunMatchingPin{RunID: runID, RuleSetID: req.RuleSetID, RuleVersion: 1}, s.created, nil
}

func (s *rulesStub) GetRunMatchingPin(_ context.Context, _, runID string) (*domain.RunMatchingPin, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return &domain.RunMatchingPin{RunID: runID, RuleVersion: 1}, nil
}

func rulesRouter(store *stubStore, a *recordingAuthZ, rules handler.MatchingRulesStore) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(store, a, &stubLedger{}, nil, &stubClose{}, zap.NewNop())
	if rules != nil {
		h.WithMatchingRules(rules)
	}
	handler.RegisterRoutes(r, h)
	return r
}

const rulesBody = `{"schema":1,"passes":[{"id":"EXACT1","kind":"EXACT_KEY","action":"CONFIRM","key":["amount","currency","reference"]}],"ambiguity":"LEAVE_UNMATCHED"}`

func createSetBody() string {
	return `{"legal_entity_id":"e-new","name":"main","rules":` + rulesBody + `,"reason":"initial"}`
}

func TestRulesHandler_AuthorizesTheRightActionOnTheRightEntity(t *testing.T) {
	cases := []struct {
		name, method, path, body string
		wantStatus               int
		wantEntity, wantAction   string
	}{
		{"publish a set", http.MethodPost, "/v1/matching-rule-sets", createSetBody(), http.StatusCreated, "e-new", "BANKREC_MATCHING_RULES_MANAGE"},
		{"publish a version", http.MethodPost, "/v1/matching-rule-sets/set-1/versions",
			`{"based_on_version":1,"rules":` + rulesBody + `,"reason":"next"}`, http.StatusCreated, "e-set", "BANKREC_MATCHING_RULES_MANAGE"},
		{"approve a version", http.MethodPost, "/v1/matching-rule-sets/set-1/versions/1/approve", "", http.StatusOK, "e-set", "BANKREC_MATCHING_RULES_APPROVE"},
		{"read a set", http.MethodGet, "/v1/matching-rule-sets/set-1", "", http.StatusOK, "e-set", "BANKREC_READ"},
		{"pin a run", http.MethodPost, "/v1/reconciliation-runs/run-1/bind-matching-rules", `{"rule_set_id":"set-1"}`, http.StatusOK, "e1", "BANKREC_RUN"},
		{"read a pin", http.MethodGet, "/v1/reconciliation-runs/run-1/matching-pin", "", http.StatusOK, "e1", "BANKREC_READ"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, rules := &recordingAuthZ{}, &rulesStub{}
			rec := doRawRequest(rulesRouter(newStubStore(), a, rules), c.method, c.path, c.body, "user-1", testTenant)
			if rec.Code != c.wantStatus {
				t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
			}
			last := a.checks[len(a.checks)-1]
			if last != (authzCheck{"user-1", c.wantEntity, c.wantAction}) {
				t.Fatalf("authz %+v, want the %s action on %s", a.checks, c.wantAction, c.wantEntity)
			}
		})
	}
}

func TestRulesHandler_DeniedPrincipalNeverReachesTheStore(t *testing.T) {
	for name, tc := range map[string]struct{ method, path, body string }{
		"publish": {http.MethodPost, "/v1/matching-rule-sets", createSetBody()},
		"version": {http.MethodPost, "/v1/matching-rule-sets/set-1/versions", `{"based_on_version":1,"rules":` + rulesBody + `,"reason":"x"}`},
		"approve": {http.MethodPost, "/v1/matching-rule-sets/set-1/versions/1/approve", ""},
		"bind":    {http.MethodPost, "/v1/reconciliation-runs/run-1/bind-matching-rules", `{"rule_set_id":"set-1"}`},
	} {
		t.Run(name, func(t *testing.T) {
			rules := &rulesStub{}
			a := &recordingAuthZ{err: domain.ErrAuthorizationDenied}
			rec := doRawRequest(rulesRouter(newStubStore(), a, rules), tc.method, tc.path, tc.body, "user-1", testTenant)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("got %d", rec.Code)
			}
			// Only the read of the set (to find its entity) may have happened; never a write.
			if rules.lastPrincipal != "" {
				t.Fatalf("a denied principal reached a write as %q", rules.lastPrincipal)
			}
		})
	}
	// Authorization outage fails closed.
	rec := doRawRequest(rulesRouter(newStubStore(), &recordingAuthZ{err: errors.New("down")}, &rulesStub{}),
		http.MethodPost, "/v1/matching-rule-sets", createSetBody(), "user-1", testTenant)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestRulesHandler_ValidatesBeforeTheStore(t *testing.T) {
	cases := map[string]struct {
		method, path, body, principal, tenant string
		want                                  int
	}{
		"no legal entity":          {http.MethodPost, "/v1/matching-rule-sets", `{"name":"main","rules":` + rulesBody + `,"reason":"x"}`, "u", testTenant, 400},
		"no based_on_version":      {http.MethodPost, "/v1/matching-rule-sets/set-1/versions", `{"rules":` + rulesBody + `,"reason":"x"}`, "u", testTenant, 400},
		"no rule_set_id":           {http.MethodPost, "/v1/reconciliation-runs/run-1/bind-matching-rules", `{}`, "u", testTenant, 400},
		"version not a number":     {http.MethodPost, "/v1/matching-rule-sets/set-1/versions/abc/approve", "", "u", testTenant, 400},
		"version zero":             {http.MethodPost, "/v1/matching-rule-sets/set-1/versions/0/approve", "", "u", testTenant, 400},
		"version negative":         {http.MethodPost, "/v1/matching-rule-sets/set-1/versions/-1/approve", "", "u", testTenant, 400},
		"malformed json":           {http.MethodPost, "/v1/matching-rule-sets", `{"legal_entity_id":`, "u", testTenant, 400},
		"unknown rules field":      {http.MethodPost, "/v1/matching-rule-sets", `{"legal_entity_id":"e","name":"m","reason":"x","rules":{"schema":1,"passes":[],"ambiguity":"LEAVE_UNMATCHED","threshold":0.9}}`, "u", testTenant, 400},
		"unknown pass field":       {http.MethodPost, "/v1/matching-rule-sets", `{"legal_entity_id":"e","name":"m","reason":"x","rules":{"schema":1,"passes":[{"id":"A","kind":"EXACT_KEY","score":1}],"ambiguity":"LEAVE_UNMATCHED"}}`, "u", testTenant, 400},
		"caller-supplied tenant":   {http.MethodPost, "/v1/matching-rule-sets", `{"tenant_id":"other","legal_entity_id":"e","name":"m","rules":` + rulesBody + `,"reason":"x"}`, "u", testTenant, 400},
		"caller-supplied approver": {http.MethodPost, "/v1/matching-rule-sets", `{"approved_by":"me","legal_entity_id":"e","name":"m","rules":` + rulesBody + `,"reason":"x"}`, "u", testTenant, 400},
		"no principal":             {http.MethodPost, "/v1/matching-rule-sets", createSetBody(), "", testTenant, 401},
		"no tenant":                {http.MethodPost, "/v1/matching-rule-sets", createSetBody(), "u", "", 401},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rules := &rulesStub{}
			rec := doRawRequest(rulesRouter(newStubStore(), &recordingAuthZ{}, rules), c.method, c.path, c.body, c.principal, c.tenant)
			if rec.Code != c.want || rules.calls != 0 {
				t.Fatalf("got %d with %d store calls: %s", rec.Code, rules.calls, rec.Body.String())
			}
		})
	}
}

func TestRulesHandler_UnconfiguredStoreFailsClosed(t *testing.T) {
	rec := doRawRequest(rulesRouter(newStubStore(), &recordingAuthZ{}, nil), http.MethodPost, "/v1/matching-rule-sets", createSetBody(), "u", testTenant)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestRulesHandler_BindIs201WhenPinnedAnd200OnReplay(t *testing.T) {
	for created, want := range map[bool]int{true: http.StatusCreated, false: http.StatusOK} {
		rec := doRawRequest(rulesRouter(newStubStore(), &recordingAuthZ{}, &rulesStub{created: created}),
			http.MethodPost, "/v1/reconciliation-runs/run-1/bind-matching-rules", `{"rule_set_id":"set-1"}`, "u", testTenant)
		if rec.Code != want {
			t.Fatalf("created=%v: got %d", created, rec.Code)
		}
	}
}

func TestRulesHandler_PassesThePrincipalAndNeverATenantFromTheBody(t *testing.T) {
	rules := &rulesStub{}
	rec := doRawRequest(rulesRouter(newStubStore(), &recordingAuthZ{}, rules), http.MethodPost, "/v1/matching-rule-sets/set-1/versions/2/approve", "", "approver-9", testTenant)
	if rec.Code != http.StatusOK || rules.lastPrincipal != "approver-9" || rules.lastSetID != "set-1" || rules.lastVersion != 2 {
		t.Fatalf("got %d, principal %q set %q version %d", rec.Code, rules.lastPrincipal, rules.lastSetID, rules.lastVersion)
	}
}

func TestRulesHandler_MapsEveryOutcome(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrInvalidMatchingRules, 400, "invalid_matching_rules"},
		{domain.ErrMatchingRuleSetExists, 409, "rule_set_exists"},
		{domain.ErrMatchingRuleSetNotFound, 404, "rule_set_not_found"},
		{domain.ErrMatchingRuleVersionNotFound, 404, "rule_version_not_found"},
		{domain.ErrMatchingRuleVersionConflict, 409, "version_conflict"},
		{domain.ErrMatchingRuleVersionApproved, 409, "version_already_approved"},
		{domain.ErrMatchingRuleSelfApproval, 403, "self_approval_forbidden"},
		{domain.ErrMatchingRuleBackdated, 422, "effective_from_backdated"},
		{domain.ErrNoEffectiveMatchingRules, 422, "no_effective_rules"},
		{domain.ErrMatchingRulesEntityMismatch, 403, "entity_scope_mismatch"},
		{domain.ErrRunMatchingRulesPinned, 409, "run_already_pinned"},
		{domain.ErrRunNotPinnable, 409, "run_not_pinnable"},
		{domain.ErrRuleResolutionChanged, 409, "rules_changed_retry"},
		{domain.ErrRunNotFound, 404, "run_not_found"},
		{domain.ErrRunMatchingRulesNotPinned, 404, "matching_rules_not_pinned"},
		{domain.ErrToleranceNotConfigured, 422, "tolerance_not_configured"},
		{domain.ErrToleranceContextNotPermitted, 422, "tolerance_context_not_permitted"},
		{domain.ErrToleranceUnsupportedBasis, 422, "tolerance_basis_unsupported"},
		{domain.ErrToleranceUnavailable, 503, "tolerance_unavailable"},
		{domain.ErrToleranceIntegrity, 502, "tolerance_integrity"},
		{domain.ErrMatchingPinInvalid, 502, "tolerance_integrity"},
		{domain.ErrMatchingRulesIntegrity, 500, "matching_rules_integrity"},
		{domain.ErrInvalidIdentifier, 400, "invalid_identifier"},
		{errors.New("boom"), 503, "store_unavailable"},
	}
	for _, c := range cases {
		t.Run(c.code+"/"+c.err.Error(), func(t *testing.T) {
			rules := &rulesStub{err: c.err}
			rec := doRawRequest(rulesRouter(newStubStore(), &recordingAuthZ{}, rules), http.MethodPost,
				"/v1/reconciliation-runs/run-1/bind-matching-rules", `{"rule_set_id":"set-1"}`, "u", testTenant)
			if rec.Code != c.status {
				t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
			}
			if !contains(rec.Body.String(), `"`+c.code+`"`) {
				t.Fatalf("body %s lacks code %s", rec.Body.String(), c.code)
			}
		})
	}
}

func TestRulesHandler_UnknownRunIs404(t *testing.T) {
	s := newStubStore()
	s.getRunErr = domain.ErrRunNotFound
	rec := doRawRequest(rulesRouter(s, &recordingAuthZ{}, &rulesStub{}), http.MethodPost,
		"/v1/reconciliation-runs/nope/bind-matching-rules", `{"rule_set_id":"set-1"}`, "u", testTenant)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d", rec.Code)
	}
}

// No caller can mark a group AUTOMATIC or carry engine provenance: the bodies
// of every manual match route that takes one refuse unknown fields (the confirm
// routes take no body: the decider is always the authenticated principal), and no route records an
// engine match.
func TestManualCallersCannotSupplyAutomaticIdentity(t *testing.T) {
	bodies := []struct{ name, path, body string }{
		{"propose-match-group with a method", "/v1/match-groups", `{"statement_line_ids":["a","b"],"journal_ids":["j"],"method":"AUTOMATIC"}`},
		{"propose-match-group with executed_by", "/v1/match-groups", `{"statement_line_ids":["a","b"],"journal_ids":["j"],"executed_by_principal_id":"engine-svc"}`},
		{"propose-match-group with provenance", "/v1/match-groups", `{"statement_line_ids":["a","b"],"journal_ids":["j"],"rule_version_id":"v","rules_sha256":"x","pass_id":"EXACT1","confidence":"EXACT_KEY"}`},
		{"direct match with a method", "/v1/statement-lines/l1/match", `{"journal_id":"j","method":"AUTOMATIC"}`},
		{"direct match with executed_by", "/v1/statement-lines/l1/match", `{"journal_id":"j","executed_by":"engine-svc"}`},
		{"propose-match with a method", "/v1/statement-lines/l1/propose-match", `{"journal_id":"j","method":"AUTOMATIC"}`},
	}
	for _, c := range bodies {
		t.Run(c.name, func(t *testing.T) {
			s := newStubStore()
			rec := doRawRequest(rulesRouter(s, &recordingAuthZ{}, &rulesStub{}), http.MethodPost, c.path, c.body, "user-1", testTenant)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
	for _, p := range []string{"/v1/match-groups/engine", "/v1/reconciliation-runs/run-1/engine-match", "/v1/reconciliation-runs/run-1/record-engine-match", "/v1/engine-matches"} {
		rec := doRawRequest(rulesRouter(newStubStore(), &recordingAuthZ{}, &rulesStub{}), http.MethodPost, p, `{}`, "user-1", testTenant)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: there must be no route that records an engine match, got %d", p, rec.Code)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
