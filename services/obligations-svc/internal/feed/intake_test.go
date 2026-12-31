package feed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
)

const (
	tTenant = "11111111-1111-1111-1111-111111111111"
	tEntity = "eeeeeeee-0000-0000-0000-000000000001"
)

type fakeStore struct {
	rules   []*domain.FeedRule
	rows    []*domain.FeedIntake
	nextID  int
	rulesFn func() []*domain.FeedRule
}

func (f *fakeStore) FeedRulesForEvent(_ context.Context, _, _, eventType string) ([]*domain.FeedRule, error) {
	var out []*domain.FeedRule
	for _, r := range f.rules {
		if r.EventType == eventType && r.RetiredAt == nil {
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *fakeStore) GetFeedRule(_ context.Context, _, id string) (*domain.FeedRule, error) {
	for _, r := range f.rules {
		if r.RuleID == id {
			return r, nil
		}
	}
	return nil, errors.New("no rule")
}
func (f *fakeStore) InsertFeedIntake(_ context.Context, in domain.FeedIntake, _ string) (*domain.FeedIntake, bool, error) {
	for _, r := range f.rows {
		if r.SourceEventID == in.SourceEventID && r.RuleID == in.RuleID {
			return r, false, nil
		}
	}
	f.nextID++
	in.IntakeID = fmt.Sprintf("i-%d", f.nextID)
	in.Attempts = 1
	c := in
	f.rows = append(f.rows, &c)
	return &c, true, nil
}
func (f *fakeStore) UpdateFeedIntake(_ context.Context, _, id string, in domain.FeedIntake, _ string) (*domain.FeedIntake, error) {
	for _, r := range f.rows {
		if r.IntakeID == id {
			r.Outcome, r.Detail, r.ClockID, r.ObligationID, r.Attempts = in.Outcome, in.Detail, in.ClockID, in.ObligationID, r.Attempts+1
			return r, nil
		}
	}
	return nil, errors.New("no intake")
}
func (f *fakeStore) GetFeedIntake(_ context.Context, _, id string) (*domain.FeedIntake, error) {
	for _, r := range f.rows {
		if r.IntakeID == id {
			return r, nil
		}
	}
	return nil, errors.New("no intake")
}
func (f *fakeStore) ListFeedIntake(_ context.Context, _ string, fl domain.FeedIntakeFilter) ([]*domain.FeedIntake, error) {
	var out []*domain.FeedIntake
	for _, r := range f.rows {
		if fl.GapsOnly && !domain.FeedIsGap(r.Outcome) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

type fakeEval struct {
	answer func(in Evaluation) (EvalResult, error)
	calls  []Evaluation
}

func (e *fakeEval) Evaluate(_ context.Context, in Evaluation) (EvalResult, error) {
	e.calls = append(e.calls, in)
	return e.answer(in)
}

func started(Evaluation) (EvalResult, error) {
	return EvalResult{Status: http.StatusCreated, ObligationID: "o-1", ClockID: "c-1", DecisionID: "dec-1"}, nil
}

var now = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func newIntake(st *fakeStore, ev *fakeEval) *Intake {
	return New(st, ev, "svc-obligations", zap.NewNop()).WithClock(func() time.Time { return now })
}

func permitRule(id, juris string) *domain.FeedRule {
	return &domain.FeedRule{RuleID: id, TenantID: tTenant, SourceService: "filing-tracker-svc", EventType: "permit.issued", JurisdictionCode: juris,
		AnchorPath: "payload.permit.issued_on", AnchorKind: domain.FeedAnchorEventDate, RuleObligationCode: "PERMIT_RENEWAL",
		ObligationDefinitionID: "d-1", ClockClass: "REGULATORY"}
}

func permitEvent(id, eventType string, extra map[string]any) []byte {
	payload := map[string]any{"permit": map[string]any{"issued_on": "2026-11-20"}, "detail": map[string]any{}}
	for k, v := range extra {
		payload[k] = v
	}
	b, _ := json.Marshal(map[string]any{"event_id": id, "event_type": eventType, "tenant_id": tTenant, "legal_entity_id": tEntity,
		"jurisdiction": "GB", "source_service": "filing-tracker-svc", "permit_id": "prm-1", "occurred_at": "2026-11-21T10:00:00Z", "payload": payload})
	return b
}

func TestAnUnmappedEventIsVisibleOnlyWhenItCarriesADate(t *testing.T) {
	st, ev := &fakeStore{}, &fakeEval{answer: started}
	in := newIntake(st, ev)
	if res, err := in.Handle(context.Background(), permitEvent("e-1", "permit.condition_added", nil)); err != nil || !res.Ignored || len(st.rows) != 0 {
		t.Fatalf("an event no one watches is ignored: %+v %v rows=%d", res, err, len(st.rows))
	}
	if _, err := in.Handle(context.Background(), permitEvent("e-2", "permit.issued", nil)); err != nil {
		t.Fatal(err)
	}
	if len(st.rows) != 1 || st.rows[0].Outcome != domain.FeedNoMapping || st.rows[0].RuleID != "" {
		t.Fatalf("a watched event with no rule must leave NO_MAPPING: %+v", st.rows)
	}
	if len(ev.calls) != 0 {
		t.Fatal("nothing may be calculated without a configured rule")
	}
}

func TestACertifiedDueDateStartsOneClockAndReplaysAreHarmless(t *testing.T) {
	st := &fakeStore{rules: []*domain.FeedRule{permitRule("r-1", "*")}}
	ev := &fakeEval{answer: started}
	in := newIntake(st, ev)
	for i := 0; i < 2; i++ {
		if _, err := in.Handle(context.Background(), permitEvent("e-1", "permit.issued", nil)); err != nil {
			t.Fatal(err)
		}
	}
	if len(st.rows) != 1 || st.rows[0].Outcome != domain.FeedClockStarted || st.rows[0].ClockID != "c-1" || st.rows[0].AnchorDate != "2026-11-20" {
		t.Fatalf("rows: %+v", st.rows)
	}
	if got := ev.calls[0]; got.Facts.EventDate != "2026-11-20" || got.JurisdictionCode != "GB" || got.IdempotencyKey != "rf-e-1-r-1" ||
		got.SourceObjectType != "permit" || got.SourceObjectID != "prm-1" || got.LegalEntityID != tEntity {
		t.Fatalf("evaluation: %+v", got)
	}
	if ev.calls[0].IdempotencyKey != ev.calls[1].IdempotencyKey {
		t.Fatal("a redelivered event must reuse its idempotency key, so the clock starts once")
	}
}

func TestMissingRulePackAndCalculationRefusalsAreGapsNotDueDates(t *testing.T) {
	cases := map[string]struct {
		res  EvalResult
		want string
	}{
		"no rule":        {EvalResult{Status: 422, Error: "calculation_refused", Outcome: "NO_OBLIGATION_RULE", DecisionID: "d"}, domain.FeedNoRule},
		"not certified":  {EvalResult{Status: 503, Error: "rule_pack_not_certified", Detail: "unverified"}, domain.FeedRuleNotCertified},
		"unsupported":    {EvalResult{Status: 422, Error: "calculation_refused", Outcome: "UNSUPPORTED_JURISDICTION"}, domain.FeedCalculationRefused},
		"ambiguous":      {EvalResult{Status: 422, Error: "calculation_refused", Outcome: "AMBIGUOUS"}, domain.FeedCalculationRefused},
		"not authorised": {EvalResult{Status: 403, Error: "forbidden"}, domain.FeedEvaluationRefused},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			st := &fakeStore{rules: []*domain.FeedRule{permitRule("r-1", "*")}}
			in := newIntake(st, &fakeEval{answer: func(Evaluation) (EvalResult, error) { return c.res, nil }})
			if _, err := in.Handle(context.Background(), permitEvent("e-1", "permit.issued", nil)); err != nil {
				t.Fatal(err)
			}
			if len(st.rows) != 1 || st.rows[0].Outcome != c.want || st.rows[0].ClockID != "" || st.rows[0].ObligationID != "" {
				t.Fatalf("want %s, got %+v", c.want, st.rows)
			}
			if !domain.FeedIsGap(st.rows[0].Outcome) {
				t.Fatal("a refusal must show as a gap")
			}
		})
	}
}

func TestAnOutageIsRetriedNotRecordedAsAGap(t *testing.T) {
	st := &fakeStore{rules: []*domain.FeedRule{permitRule("r-1", "*")}}
	in := newIntake(st, &fakeEval{answer: func(Evaluation) (EvalResult, error) {
		return EvalResult{Status: 503, Error: "jurisdiction_service_unavailable"}, nil
	}})
	if _, err := in.Handle(context.Background(), permitEvent("e-1", "permit.issued", nil)); err == nil {
		t.Fatal("an outage must be returned so the event is retried")
	}
	if len(st.rows) != 0 {
		t.Fatalf("an outage is not a rule gap: %+v", st.rows)
	}
}

func TestADateCalculatedExpiryNeverOutranksAuthorityEvidence(t *testing.T) {
	st := &fakeStore{rules: []*domain.FeedRule{{RuleID: "r-x", TenantID: tTenant, SourceService: "filing-tracker-svc", EventType: "permit.expired", JurisdictionCode: "*",
		AnchorPath: "payload.detail.expires_on", AnchorKind: domain.FeedAnchorEventDate, RuleObligationCode: "PERMIT_LAPSE", ObligationDefinitionID: "d-1", ClockClass: "REGULATORY"}}}
	ev := &fakeEval{answer: started}
	in := newIntake(st, ev)
	sweep := permitEvent("e-9", "permit.expired", map[string]any{"detail": map[string]any{"basis": "DATE_ONLY", "expires_on": "2026-11-30"}})
	if _, err := in.Handle(context.Background(), sweep); err != nil {
		t.Fatal(err)
	}
	if len(st.rows) != 1 || st.rows[0].Outcome != domain.FeedBasisNotAuthority || len(ev.calls) != 0 {
		t.Fatalf("a DATE_ONLY expiry must not start a certified clock: rows=%+v calls=%d", st.rows, len(ev.calls))
	}
	office := permitEvent("e-10", "permit.expired", map[string]any{"detail": map[string]any{"expires_on": "2026-11-30", "evidence_ref": "authority-notice"}})
	if _, err := in.Handle(context.Background(), office); err != nil {
		t.Fatal(err)
	}
	if len(ev.calls) != 1 {
		t.Fatalf("an authority-recorded expiry is asked of the jurisdiction service: %d calls", len(ev.calls))
	}
	if domain.FeedReevaluable(domain.FeedBasisNotAuthority) {
		t.Fatal("waiting never makes a calculated date authoritative")
	}
}

func TestNoJurisdictionOrNoDateLeavesAVisibleGap(t *testing.T) {
	st := &fakeStore{rules: []*domain.FeedRule{permitRule("r-1", "*")}}
	ev := &fakeEval{answer: started}
	in := newIntake(st, ev)
	var noJuris map[string]any
	_ = json.Unmarshal(permitEvent("e-1", "permit.issued", nil), &noJuris)
	delete(noJuris, "jurisdiction")
	raw, _ := json.Marshal(noJuris)
	_, _ = in.Handle(context.Background(), raw)
	_, _ = in.Handle(context.Background(), permitEvent("e-2", "permit.issued", map[string]any{"permit": map[string]any{"issued_on": "soon"}}))
	if len(st.rows) != 2 || st.rows[0].Outcome != domain.FeedNoJurisdiction || st.rows[1].Outcome != domain.FeedNoAnchor || len(ev.calls) != 0 {
		t.Fatalf("rows: %+v calls: %d", st.rows, len(ev.calls))
	}
}

func TestARuleForAnotherJurisdictionDoesNotMatchAndIsShown(t *testing.T) {
	st := &fakeStore{rules: []*domain.FeedRule{permitRule("r-fr", "FR")}}
	ev := &fakeEval{answer: started}
	in := newIntake(st, ev)
	if _, err := in.Handle(context.Background(), permitEvent("e-1", "permit.issued", nil)); err != nil {
		t.Fatal(err)
	}
	if len(ev.calls) != 0 || len(st.rows) != 1 || st.rows[0].Outcome != domain.FeedNoMapping || st.rows[0].JurisdictionCode != "GB" {
		t.Fatalf("calls=%d rows=%+v", len(ev.calls), st.rows)
	}
}

func TestReevaluationStartsAClockOnlyOnceTheContentExists(t *testing.T) {
	st := &fakeStore{rules: []*domain.FeedRule{permitRule("r-1", "*")}}
	answer := EvalResult{Status: 422, Error: "calculation_refused", Outcome: "NO_OBLIGATION_RULE"}
	ev := &fakeEval{answer: func(Evaluation) (EvalResult, error) { return answer, nil }}
	in := newIntake(st, ev)
	_, _ = in.Handle(context.Background(), permitEvent("e-1", "permit.issued", nil))
	res, err := in.Reevaluate(context.Background(), tTenant, tEntity, "ops", 50)
	if err != nil || res.Examined != 1 || res.StillGap != 1 || res.Started != 0 || st.rows[0].Attempts != 2 {
		t.Fatalf("while no rule exists it stays a gap: %+v %v attempts=%d", res, err, st.rows[0].Attempts)
	}
	answer = EvalResult{Status: 201, ObligationID: "o-1", ClockID: "c-1"}
	res, _ = in.Reevaluate(context.Background(), tTenant, tEntity, "ops", 50)
	if res.Started != 1 || st.rows[0].Outcome != domain.FeedClockStarted || st.rows[0].ClockID != "c-1" {
		t.Fatalf("after content: %+v row=%+v", res, st.rows[0])
	}
	if res, _ := in.Reevaluate(context.Background(), tTenant, tEntity, "ops", 50); res.Examined != 0 {
		t.Fatalf("a started clock is final and never re-evaluated: %+v", res)
	}
}

func TestAMappingConfiguredLaterSupersedesTheNoMappingRow(t *testing.T) {
	st := &fakeStore{}
	ev := &fakeEval{answer: started}
	in := newIntake(st, ev)
	_, _ = in.Handle(context.Background(), permitEvent("e-1", "permit.issued", nil))
	if res, _ := in.Reevaluate(context.Background(), tTenant, tEntity, "ops", 50); res.StillGap != 1 || len(ev.calls) != 0 {
		t.Fatalf("with still no rule nothing changes: %+v", res)
	}
	st.rules = append(st.rules, permitRule("r-1", "*"))
	res, err := in.Reevaluate(context.Background(), tTenant, tEntity, "ops", 50)
	if err != nil || res.Superseded != 1 || res.Started != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	var started, superseded int
	for _, r := range st.rows {
		switch r.Outcome {
		case domain.FeedClockStarted:
			started++
		case domain.FeedSuperseded:
			superseded++
		}
	}
	if started != 1 || superseded != 1 {
		t.Fatalf("rows: %+v", st.rows)
	}
}

func TestTheServicesOwnEventsAndMalformedEventsAreIgnored(t *testing.T) {
	in := newIntake(&fakeStore{rules: []*domain.FeedRule{permitRule("r-1", "*")}}, &fakeEval{answer: started})
	for name, raw := range map[string]string{"junk": `not json`, "no object": `{"event_id":"e","event_type":"permit.issued","tenant_id":"` + tTenant + `"}`,
		"own": `{"event_id":"e","event_type":"permit.issued","tenant_id":"` + tTenant + `","source_service":"obligations-svc","permit_id":"p"}`} {
		if res, err := in.Handle(context.Background(), []byte(raw)); err != nil || !res.Ignored {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
	}
}
