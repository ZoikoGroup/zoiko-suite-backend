package handler_test

// LEG-12 licence evaluation routes: the evaluator is a fake of jurisdiction-rules-svc licences:evaluate.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/handler"
	"zoiko.io/obligations-svc/internal/jurisdiction"
	svcmiddleware "zoiko.io/obligations-svc/internal/middleware"
	"zoiko.io/obligations-svc/internal/store"
)

const licEntity = "eeeeeeee-0000-0000-0000-0000000000a1"

type fakeLicenceEvaluator struct {
	ans   *domain.LicenceAnswer
	err   error
	calls []jurisdiction.LicenceRequest
	keys  []string
}

func (f *fakeLicenceEvaluator) EvaluateLicence(_ context.Context, r jurisdiction.LicenceRequest, key string) (*domain.LicenceAnswer, error) {
	f.calls = append(f.calls, r)
	f.keys = append(f.keys, key)
	return f.ans, f.err
}

type memLicenceStore struct {
	byKey map[string]*domain.LicenceEvaluation
	hash  map[string]string
	recs  []domain.RecordLicenceParams
}

func (m *memLicenceStore) FindLicenceEvaluationByKey(_ context.Context, _, key, h string) (*domain.LicenceEvaluation, error) {
	e, ok := m.byKey[key]
	if !ok {
		return nil, nil
	}
	if m.hash[key] != h {
		return nil, store.ErrLicenceKeyConflict
	}
	return e, nil
}

func (m *memLicenceStore) RecordLicenceEvaluation(_ context.Context, tenant string, p domain.RecordLicenceParams) (*domain.LicenceEvaluation, bool, error) {
	m.recs = append(m.recs, p)
	e := &domain.LicenceEvaluation{EvaluationID: "11111111-1111-1111-1111-111111111111", TenantID: tenant, LegalEntityID: p.LegalEntityID,
		LicenceCode: p.LicenceCode, Outcome: p.Answer.Outcome, RenewalOffsetDays: p.RenewalOffsetDays, GraceOffsetDays: p.GraceOffsetDays,
		DerivedMilestones: domain.LicenceMilestones(p.RenewalOffsetDays, p.GraceOffsetDays), IdempotencyKey: p.IdempotencyKey}
	if p.Answer.Outcome == domain.LicenceOutcomeEvaluated {
		u := p.Answer.ValidUntil
		e.ValidUntil = &u
	}
	if m.byKey == nil {
		m.byKey, m.hash = map[string]*domain.LicenceEvaluation{}, map[string]string{}
	}
	m.byKey[p.IdempotencyKey], m.hash[p.IdempotencyKey] = e, p.RequestHash
	return e, true, nil
}

func (m *memLicenceStore) GetLicenceEvaluation(_ context.Context, _, id string) (*domain.LicenceEvaluation, error) {
	for _, e := range m.byKey {
		if e.EvaluationID == id {
			return e, nil
		}
	}
	return nil, domain.ErrLicenceEvaluationNotFound
}

func (m *memLicenceStore) ListLicenceEvaluations(context.Context, string, string, string, int) ([]*domain.LicenceEvaluation, error) {
	out := []*domain.LicenceEvaluation{}
	for _, e := range m.byKey {
		out = append(out, e)
	}
	return out, nil
}

type licenceRig struct {
	*clockRig
	ev  *fakeLicenceEvaluator
	mem *memLicenceStore
}

func newLicenceRig(t *testing.T, ev jurisdiction.LicenceEvaluator) *licenceRig {
	t.Helper()
	cr := newClockRig(t)
	mem := &memLicenceStore{}
	st := &stubStore{findObligation: &domain.Obligation{ObligationID: tOblID, LegalEntityID: licEntity, ObligationStatus: "OPEN", ObligationType: "FILING", Version: 1}}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(st, &stubValidator{}, cr.authz, zap.NewNop())
	h.WithLicenceEvaluations(mem, ev)
	handler.RegisterRoutes(r, h)
	cr.router = r
	f, _ := ev.(*fakeLicenceEvaluator)
	return &licenceRig{clockRig: cr, ev: f, mem: mem}
}

func evaluatedAnswer() *domain.LicenceAnswer {
	d := 103
	return &domain.LicenceAnswer{DecisionID: "dec-7", Outcome: domain.LicenceOutcomeEvaluated, Status: "RENEWAL_WINDOW", ValidUntil: "2027-03-31",
		RenewalWindowOpens: "2026-12-31", GraceEndsOn: "2027-04-30", DaysToExpiry: &d, PackRef: "gb", RuleID: "r-9"}
}

const licBody = `{"legal_entity_id":"` + licEntity + `","jurisdiction":"GB","licence_code":"TRADE","issue_date":"2026-04-01","as_of":"2026-09-18"}`

func TestLicenceEvaluation_RecordsTheAnswerWithANegativeRenewalOffset(t *testing.T) {
	rig := newLicenceRig(t, &fakeLicenceEvaluator{ans: evaluatedAnswer()})
	w := rig.do(t, http.MethodPost, "/v1/licence-evaluations", licBody, map[string]string{"Idempotency-Key": "k-1"})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var got domain.LicenceEvaluation
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.RenewalOffsetDays == nil || *got.RenewalOffsetDays != -90 || got.GraceOffsetDays == nil || *got.GraceOffsetDays != 30 {
		t.Fatalf("offsets: %+v", got)
	}
	if len(got.DerivedMilestones) != 2 || got.DerivedMilestones[0].OffsetSeconds != -90*86400 {
		t.Fatalf("milestones: %+v", got.DerivedMilestones)
	}
	if len(rig.ev.calls) != 1 || rig.ev.calls[0].Jurisdiction != "GB" || rig.ev.keys[0] != "obligations-licence:k-1" {
		t.Fatalf("upstream call: %+v %v", rig.ev.calls, rig.ev.keys)
	}
	if rig.mem.recs[0].Actor != testPrincipal || rig.mem.recs[0].LegalEntityID != licEntity {
		t.Fatalf("recorded: %+v", rig.mem.recs[0])
	}
	if w.Header().Get("Location") == "" {
		t.Fatal("expected a Location header")
	}
}

func TestLicenceEvaluation_ReplayDoesNotAskAgain(t *testing.T) {
	rig := newLicenceRig(t, &fakeLicenceEvaluator{ans: evaluatedAnswer()})
	rig.do(t, http.MethodPost, "/v1/licence-evaluations", licBody, map[string]string{"Idempotency-Key": "k-1"})
	w := rig.do(t, http.MethodPost, "/v1/licence-evaluations", licBody, map[string]string{"Idempotency-Key": "k-1"})
	if w.Code != http.StatusOK || len(rig.ev.calls) != 1 {
		t.Fatalf("expected a 200 replay with one upstream call, got %d / %d calls", w.Code, len(rig.ev.calls))
	}
	other := strings.Replace(licBody, "TRADE", "OTHER", 1)
	w = rig.do(t, http.MethodPost, "/v1/licence-evaluations", other, map[string]string{"Idempotency-Key": "k-1"})
	if w.Code != http.StatusConflict {
		t.Fatalf("a reused key with a different request is a conflict, got %d", w.Code)
	}
}

func TestLicenceEvaluation_NoRuleIsRecordedAsAGapNeverADate(t *testing.T) {
	rig := newLicenceRig(t, &fakeLicenceEvaluator{ans: &domain.LicenceAnswer{DecisionID: "dec-8", Outcome: "NO_RULE"}})
	w := rig.do(t, http.MethodPost, "/v1/licence-evaluations", licBody, map[string]string{"Idempotency-Key": "k-2"})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422, got %d: %s", w.Code, w.Body.String())
	}
	var got domain.LicenceEvaluation
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got.Outcome != "NO_RULE" || got.ValidUntil != nil || got.RenewalOffsetDays != nil || len(got.DerivedMilestones) != 0 {
		t.Fatalf("a refusal carries no dates: %+v", got)
	}
}

func TestLicenceEvaluation_ConnectorStatesFailClosed(t *testing.T) {
	cases := map[string]struct {
		err    error
		status int
		code   string
	}{
		"not configured": {domain.ErrLicenceEvaluatorNotConfigured, 503, "licence_connector_not_configured"},
		"unverified":     {fmt.Errorf("%w: %w", domain.ErrJurisdictionServiceUnavailable, domain.ErrRulePackNotCertified), 503, "rule_pack_not_certified"},
		"outage":         {domain.ErrJurisdictionServiceUnavailable, 503, "jurisdiction_service_unavailable"},
		"denied":         {domain.ErrAuthorizationDenied, 403, "licence_evaluation_forbidden"},
		"facts":          {domain.ErrInvalidField, 400, "invalid_facts"},
	}
	for name, c := range cases {
		rig := newLicenceRig(t, &fakeLicenceEvaluator{err: c.err})
		w := rig.do(t, http.MethodPost, "/v1/licence-evaluations", licBody, map[string]string{"Idempotency-Key": "k"})
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.code) {
			t.Errorf("%s: expected %d %s, got %d %s", name, c.status, c.code, w.Code, w.Body.String())
		}
		if len(rig.mem.recs) != 0 {
			t.Errorf("%s: nothing may be recorded when no answer was given", name)
		}
	}
}

func TestLicenceEvaluation_ContradictoryUpstreamAnswerIsRefused(t *testing.T) {
	a := evaluatedAnswer()
	a.RenewalWindowOpens = "2027-05-01"
	rig := newLicenceRig(t, &fakeLicenceEvaluator{ans: a})
	w := rig.do(t, http.MethodPost, "/v1/licence-evaluations", licBody, map[string]string{"Idempotency-Key": "k"})
	if w.Code != http.StatusBadGateway || len(rig.mem.recs) != 0 {
		t.Fatalf("expected 502 and no record, got %d: %s", w.Code, w.Body.String())
	}
}

func TestLicenceEvaluation_Validation(t *testing.T) {
	rig := newLicenceRig(t, &fakeLicenceEvaluator{ans: evaluatedAnswer()})
	for name, c := range map[string]struct {
		body string
		key  string
		want int
	}{
		"no key":        {licBody, "", http.StatusBadRequest},
		"bad date":      {strings.Replace(licBody, "2026-04-01", "April", 1), "k", http.StatusBadRequest},
		"bad entity":    {strings.Replace(licBody, licEntity, "nope", 1), "k", http.StatusBadRequest},
		"unknown field": {strings.Replace(licBody, "{", `{"valid_until":"2030-01-01",`, 1), "k", http.StatusBadRequest},
	} {
		h := map[string]string{}
		if c.key != "" {
			h["Idempotency-Key"] = c.key
		}
		if w := rig.do(t, http.MethodPost, "/v1/licence-evaluations", c.body, h); w.Code != c.want {
			t.Errorf("%s: expected %d, got %d: %s", name, c.want, w.Code, w.Body.String())
		}
	}
	if len(rig.ev.calls) != 0 {
		t.Fatal("an invalid request must not reach jurisdiction-rules-svc")
	}
}

func TestLicenceEvaluation_AuthorizationAndObligationScope(t *testing.T) {
	rig := newLicenceRig(t, &fakeLicenceEvaluator{ans: evaluatedAnswer()})
	rig.authz.deny["OBLIGATION_CLOCK_CREATE"] = true
	if w := rig.do(t, http.MethodPost, "/v1/licence-evaluations", licBody, map[string]string{"Idempotency-Key": "k"}); w.Code != http.StatusForbidden || len(rig.ev.calls) != 0 {
		t.Fatalf("expected 403 before any upstream call, got %d", w.Code)
	}
	rig.authz.deny["OBLIGATION_CLOCK_CREATE"] = false
	withOb := strings.Replace(licBody, "{", `{"obligation_id":"`+tOblID+`",`, 1)
	if !strings.Contains(tOblID, "-") {
		t.Skip("test obligation id is not a uuid")
	}
	otherEntity := strings.Replace(withOb, licEntity, "eeeeeeee-0000-0000-0000-0000000000b2", 1)
	if w := rig.do(t, http.MethodPost, "/v1/licence-evaluations", otherEntity, map[string]string{"Idempotency-Key": "k2"}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("an obligation of another entity is refused, got %d: %s", w.Code, w.Body.String())
	}
}

func TestLicenceEvaluation_ReadsAreGatedAndDefaultIsUnavailable(t *testing.T) {
	rig := newLicenceRig(t, &fakeLicenceEvaluator{ans: evaluatedAnswer()})
	rig.do(t, http.MethodPost, "/v1/licence-evaluations", licBody, map[string]string{"Idempotency-Key": "k"})
	if w := rig.do(t, http.MethodGet, "/v1/licence-evaluations?legal_entity_id="+licEntity, "", nil); w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if w := rig.do(t, http.MethodGet, "/v1/licence-evaluations", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("legal_entity_id is required, got %d", w.Code)
	}
	if w := rig.do(t, http.MethodGet, "/v1/licence-evaluations/11111111-1111-1111-1111-111111111111", "", nil); w.Code != http.StatusOK {
		t.Fatalf("get: %d", w.Code)
	}
	if w := rig.do(t, http.MethodGet, "/v1/licence-evaluations/22222222-1111-1111-1111-111111111111", "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown id: %d", w.Code)
	}
	rig.authz.deny["OBLIGATION_READ"] = true
	if w := rig.do(t, http.MethodGet, "/v1/licence-evaluations?legal_entity_id="+licEntity, "", nil); w.Code != http.StatusForbidden {
		t.Fatalf("list must be gated: %d", w.Code)
	}

	// without WithLicenceEvaluations the routes answer 503
	cr := newClockRig(t)
	if w := cr.do(t, http.MethodGet, "/v1/licence-evaluations?legal_entity_id="+licEntity, "", nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when not wired, got %d", w.Code)
	}
}
