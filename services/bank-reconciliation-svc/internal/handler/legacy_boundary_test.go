package handler_test

// BR-04a follow-ups: (1) the legacy caller-sourced /auto-match endpoint cannot
// match a run that is pinned to matching rules, while an unpinned legacy run
// keeps its behaviour; (2) the matching engine's service identity is refused
// at the certification endpoint, before the store is reached.

import (
	"errors"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

func legacyAutoMatchRouter(s *stubStore, rules handler.MatchingRulesStore) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubLedger{journal: finalizedJournal("e1", exact.Must("1000"))}, nil, &stubClose{}, zap.NewNop())
	if rules != nil {
		h.WithMatchingRules(rules)
	}
	handler.RegisterRoutes(r, h)
	return r
}

func legacyFixture() (*stubStore, domain.RunAutomaticMatchingRequest) {
	s := newStubStore()
	line := domain.StatementLine{StatementLineID: "l1", TenantID: "t1", LegalEntityID: "e1", Amount: exact.Must("1000"),
		Status: domain.StatementLineStatusUnmatched, GLCashAccountCode: cashAcct()}
	s.lines["l1"] = &line
	s.unmatchedInPopulation = []domain.StatementLine{line}
	pop := "pop-1"
	s.runPopulationID = &pop
	return s, domain.RunAutomaticMatchingRequest{Candidates: []domain.AutoMatchCandidate{{StatementLineID: "l1", JournalID: "j1"}}}
}

// An unpinned (legacy) run keeps its behaviour, with the rules store wired or not.
func TestLegacyAutoMatch_UnpinnedRunIsUnchanged(t *testing.T) {
	for name, rules := range map[string]handler.MatchingRulesStore{
		"rules store wired": &rulesStub{err: domain.ErrRunMatchingRulesNotPinned},
		"rules store unset": nil,
	} {
		t.Run(name, func(t *testing.T) {
			s, req := legacyFixture()
			rec := doRequest(legacyAutoMatchRouter(s, rules), http.MethodPost, "/v1/reconciliation-runs/run-1/auto-match", req, "principal-1")
			if rec.Code != http.StatusOK || s.lines["l1"].Status != domain.StatementLineStatusMatched {
				t.Fatalf("got %d, line %s: %s", rec.Code, s.lines["l1"].Status, rec.Body.String())
			}
		})
	}
}

// A run pinned to matching rules cannot be matched by caller-supplied candidates.
func TestLegacyAutoMatch_PinnedRunCannotBypassThePinnedWorkflow(t *testing.T) {
	s, req := legacyFixture()
	rec := doRequest(legacyAutoMatchRouter(s, &rulesStub{}), http.MethodPost, "/v1/reconciliation-runs/run-1/auto-match", req, "principal-1")
	if rec.Code != http.StatusConflict || !contains(rec.Body.String(), "run_pinned_to_matching_rules") {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if s.lines["l1"].Status != domain.StatementLineStatusUnmatched {
		t.Fatalf("a refused call must leave the line untouched, got %s", s.lines["l1"].Status)
	}
}

// If the pin cannot be read the endpoint fails closed rather than assuming "unpinned".
func TestLegacyAutoMatch_PinLookupFailureFailsClosed(t *testing.T) {
	s, req := legacyFixture()
	rec := doRequest(legacyAutoMatchRouter(s, &rulesStub{err: errors.New("db down")}), http.MethodPost, "/v1/reconciliation-runs/run-1/auto-match", req, "principal-1")
	if rec.Code != http.StatusServiceUnavailable || s.lines["l1"].Status != domain.StatementLineStatusUnmatched {
		t.Fatalf("got %d, line %s", rec.Code, s.lines["l1"].Status)
	}
}

func TestCertify_EngineIdentityIsRefusedAtTheHandler(t *testing.T) {
	const engine = "service:bank-reconciliation-svc:matching-engine"
	s := newStubStore()
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	handler.RegisterRoutes(r, handler.New(s, &stubAuthZ{}, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).WithEngineIdentity(engine))

	// Authorization allows everything here, and the engine identity is still refused.
	rec := doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, engine)
	if rec.Code != http.StatusForbidden || !contains(rec.Body.String(), "engine_identity_cannot_certify") {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if s.certifyCalls != 0 {
		t.Fatalf("the store was reached %d time(s): no certificate or certification event may be created", s.certifyCalls)
	}
	// An ordinary certifier still reaches the store.
	rec = doRequest(r, http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "certifier-1")
	if rec.Code == http.StatusForbidden || s.certifyCalls != 1 {
		t.Fatalf("an ordinary certifier must still reach the store: %d, calls %d", rec.Code, s.certifyCalls)
	}
}
