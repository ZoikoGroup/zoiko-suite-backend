package handler_test

// LEG-12 register feed: the in-process evaluator over POST /v1/obligations/evaluate, and the rule and gap routes.

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/feed"
	"zoiko.io/obligations-svc/internal/handler"
	svcmiddleware "zoiko.io/obligations-svc/internal/middleware"
)

const (
	feedDefID  = "dddddddd-0000-0000-0000-000000000001"
	feedEntity = "eeeeeeee-0000-0000-0000-000000000001"
)

type memFeedStore struct {
	rules   []*domain.FeedRule
	intake  []*domain.FeedIntake
	counts  map[string]int
	created []domain.CreateFeedRuleRequest
}

func (m *memFeedStore) CreateFeedRule(_ context.Context, tenant string, req domain.CreateFeedRuleRequest, actor string) (*domain.FeedRule, error) {
	m.created = append(m.created, req)
	r := &domain.FeedRule{RuleID: "r-1", TenantID: tenant, EventType: req.EventType, CreatedBy: actor}
	m.rules = append(m.rules, r)
	return r, nil
}
func (m *memFeedStore) ListFeedRules(context.Context, string, string, bool) ([]*domain.FeedRule, error) {
	return m.rules, nil
}
func (m *memFeedStore) RetireFeedRule(context.Context, string, string, string, string) (*domain.FeedRule, error) {
	return nil, fmt.Errorf("not used")
}
func (m *memFeedStore) ListFeedIntake(_ context.Context, _ string, f domain.FeedIntakeFilter) ([]*domain.FeedIntake, error) {
	var out []*domain.FeedIntake
	for _, i := range m.intake {
		if f.GapsOnly && !domain.FeedIsGap(i.Outcome) {
			continue
		}
		out = append(out, i)
	}
	return out, nil
}
func (m *memFeedStore) FeedIntakeCounts(context.Context, string, string) (map[string]int, error) {
	return m.counts, nil
}

type feedRig struct {
	*clockRig
	store *stubStore
	feed  *memFeedStore
	h     *handler.Handler
	eval  *handler.FeedEvaluator
}

func newFeedRig(t *testing.T) *feedRig {
	t.Helper()
	cr := newClockRig(t)
	st := &stubStore{
		findObligation: &domain.Obligation{ObligationID: tOblID, LegalEntityID: feedEntity, ObligationStatus: "OPEN", ObligationType: "FILING", Version: 1},
		obligation:     &domain.Obligation{ObligationID: tOblID, LegalEntityID: feedEntity, ObligationStatus: "OPEN", ObligationType: "FILING", Version: 1},
		definition: &domain.ObligationDefinition{ObligationDefinitionID: feedDefID, DefinitionStatus: "ACTIVE", CurrentVersion: 1,
			Current: &domain.ObligationDefinitionVersion{Version: 1, JurisdictionID: "GB", ObligationType: "FILING", ObligationSourceType: "STATUTE",
				ObligationSourceID: "src-1", SourceReference: "ref-1", SeverityLevel: "HIGH", ResponsibleFunction: "LEGAL"}},
		obligationCreated: true,
	}
	fs := &memFeedStore{counts: map[string]int{}}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(st, &stubValidator{}, cr.authz, zap.NewNop()).WithClocks(cr.clocks, cr.calc, cr.wf).WithClock(func() time.Time { return cr.now })
	h.WithRegisterFeed(fs, nil)
	handler.RegisterRoutes(r, h)
	handler.RegisterRegisterFeedRoutes(r, h)
	cr.router = r
	return &feedRig{clockRig: cr, store: st, feed: fs, h: h, eval: h.NewFeedEvaluator("svc-obligations")}
}

func feedEval(rig *feedRig) feed.Evaluation {
	return feed.Evaluation{
		TenantID: testTenant, LegalEntityID: feedEntity, IdempotencyKey: "rf-evt-1-r-1", CorrelationID: "corr-1",
		Rule:             &domain.FeedRule{RuleID: "r-1", ObligationDefinitionID: feedDefID, RuleObligationCode: "PERMIT_RENEWAL", ClockClass: "REGULATORY"},
		JurisdictionCode: "GB", Facts: domain.DueFacts{EventDate: "2026-11-01"}, EventID: "evt-1", EventType: "permit.issued",
		EventTime: rig.now.Add(-time.Hour), SourceObjectType: "permit", SourceObjectID: "prm-1",
	}
}

func TestFeedEvaluator_StartsAClockThroughTheEvaluatePath(t *testing.T) {
	rig := newFeedRig(t)
	res, err := rig.eval.Evaluate(context.Background(), feedEval(rig))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != http.StatusCreated || res.ClockID != tClockID || res.ObligationID != tOblID {
		t.Fatalf("expected a started clock, got %+v", res)
	}
	if len(rig.calc.reqs) != 1 || rig.calc.reqs[0].Jurisdiction != "GB" || rig.calc.reqs[0].ObligationCode != "PERMIT_RENEWAL" || rig.calc.reqs[0].EventDate != "2026-11-01" {
		t.Fatalf("the jurisdiction service was asked the wrong question: %+v", rig.calc.reqs)
	}
	if len(rig.clocks.started) != 1 || rig.clocks.started[0].Trigger.EventID != "evt-1" || rig.clocks.started[0].Actor != "svc-obligations" {
		t.Fatalf("clock start: %+v", rig.clocks.started)
	}
}

func TestFeedEvaluator_NoRuleIsARefusalNeverADueDate(t *testing.T) {
	rig := newFeedRig(t)
	rig.calc.calc = &domain.Calculation{DecisionID: "dec-9", Outcome: "NO_OBLIGATION_RULE", Message: "no rule"}
	res, err := rig.eval.Evaluate(context.Background(), feedEval(rig))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != http.StatusUnprocessableEntity || res.Error != "calculation_refused" || res.Outcome != "NO_OBLIGATION_RULE" || res.DecisionID != "dec-9" {
		t.Fatalf("expected a calculation refusal, got %+v", res)
	}
	if len(rig.clocks.started) != 0 || rig.store.createParams.ObligationCode != "" {
		t.Fatal("an obligation or clock was raised without a calculated due date")
	}
}

func TestFeedEvaluator_UnverifiedPackIsNotCertifiedAndOutageIsAnOutage(t *testing.T) {
	rig := newFeedRig(t)
	rig.calc.calc = nil
	rig.calc.err = fmt.Errorf("%w: %w", domain.ErrJurisdictionServiceUnavailable, domain.ErrRulePackNotCertified)
	res, _ := rig.eval.Evaluate(context.Background(), feedEval(rig))
	if res.Status != http.StatusServiceUnavailable || res.Error != "rule_pack_not_certified" {
		t.Fatalf("expected rule_pack_not_certified, got %+v", res)
	}
	rig.calc.err = domain.ErrJurisdictionServiceUnavailable
	res, _ = rig.eval.Evaluate(context.Background(), feedEval(rig))
	if res.Status != http.StatusServiceUnavailable || res.Error != "jurisdiction_service_unavailable" {
		t.Fatalf("expected an outage, got %+v", res)
	}
}

func TestFeedEvaluator_ThePrincipalMustHoldTheClockAndObligationGrants(t *testing.T) {
	rig := newFeedRig(t)
	rig.authz.deny["OBLIGATION_CLOCK_CREATE"] = true
	res, _ := rig.eval.Evaluate(context.Background(), feedEval(rig))
	if res.Status != http.StatusForbidden {
		t.Fatalf("expected 403 for a principal without OBLIGATION_CLOCK_CREATE, got %+v", res)
	}
	if len(rig.clocks.started) != 0 {
		t.Fatal("a clock was started without the grant")
	}
}

func (rig *feedRig) call(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := withIdentity(httptest.NewRequest(method, path, bytes.NewBufferString(body)))
	req.Header.Set("Idempotency-Key", "k-feed")
	w := httptest.NewRecorder()
	rig.router.ServeHTTP(w, req)
	return w
}

const feedRuleBody = `{"source_service":"filing-tracker-svc","event_type":"permit.issued","anchor_path":"payload.permit.issued_on","anchor_kind":"EVENT_DATE",
 "rule_obligation_code":"PERMIT_RENEWAL","obligation_definition_id":"` + feedDefID + `","clock_class":"REGULATORY","reason":"content owner mapping"}`

func TestFeedRules_AreMaintainedAtPlatformScopeAndValidated(t *testing.T) {
	rig := newFeedRig(t)
	if w := rig.call(t, http.MethodPost, "/v1/register-feed/rules", feedRuleBody); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if len(rig.feed.created) != 1 || rig.feed.created[0].JurisdictionCode != "*" {
		t.Fatalf("a rule without a jurisdiction applies to any: %+v", rig.feed.created)
	}
	bad := strings.Replace(feedRuleBody, `"anchor_kind":"EVENT_DATE"`, `"anchor_kind":"DUE_DATE"`, 1)
	if w := rig.call(t, http.MethodPost, "/v1/register-feed/rules", bad); w.Code != http.StatusBadRequest {
		t.Fatalf("an anchor that is not a calculation fact must be refused: %d", w.Code)
	}
	noReason := strings.Replace(feedRuleBody, `,"reason":"content owner mapping"`, ``, 1)
	if w := rig.call(t, http.MethodPost, "/v1/register-feed/rules", noReason); w.Code != http.StatusBadRequest {
		t.Fatalf("a rule needs a reason: %d", w.Code)
	}
	rig.authz.deny["OBLIGATION_DEFINITION_MANAGE"] = true
	if w := rig.call(t, http.MethodPost, "/v1/register-feed/rules", feedRuleBody); w.Code != http.StatusForbidden {
		t.Fatalf("without OBLIGATION_DEFINITION_MANAGE: %d", w.Code)
	}
}

func TestFeedGaps_ShowWhyAndNeverReadAsNothingDue(t *testing.T) {
	rig := newFeedRig(t)
	rig.feed.intake = []*domain.FeedIntake{
		{IntakeID: "i-1", Outcome: domain.FeedNoRule, EventType: "permit.issued", Detail: map[string]any{"why": "no rule"}},
		{IntakeID: "i-2", Outcome: domain.FeedClockStarted, EventType: "permit.issued"},
	}
	rig.feed.counts = map[string]int{domain.FeedNoRule: 1, domain.FeedClockStarted: 1}
	w := rig.call(t, http.MethodGet, "/v1/obligation-calendar/register-feed?legal_entity_id="+feedEntity, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"gap_count":1`) || !strings.Contains(w.Body.String(), "NO_RULE") || strings.Contains(w.Body.String(), `"i-2"`) {
		t.Fatalf("gaps: %d %s", w.Code, w.Body.String())
	}
	if w := rig.call(t, http.MethodGet, "/v1/obligation-calendar/register-feed", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("an entity is required for authorization: %d", w.Code)
	}
	rig.authz.deny["OBLIGATION_READ"] = true
	if w := rig.call(t, http.MethodGet, "/v1/obligation-calendar/register-feed?legal_entity_id="+feedEntity, ""); w.Code != http.StatusForbidden {
		t.Fatalf("without OBLIGATION_READ: %d", w.Code)
	}
}

func TestFeedRoutes_AnswerUnavailableWithoutTheFeed(t *testing.T) {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(&stubStore{}, &stubValidator{}, &actionAuthz{deny: map[string]bool{}}, zap.NewNop())
	handler.RegisterRegisterFeedRoutes(r, h)
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/v1/register-feed/rules", nil))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", w.Code)
	}
}
