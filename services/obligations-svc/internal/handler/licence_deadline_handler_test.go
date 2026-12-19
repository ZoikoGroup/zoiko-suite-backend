package handler_test

// LEG-12 certified licence deadline routes. Permit facts, the rule pack and the calendar are fakes of their ports; the
// store is an in-memory chain with the same version and no-change semantics as the Postgres store.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/handler"
	"zoiko.io/obligations-svc/internal/jurisdiction"
	"zoiko.io/obligations-svc/internal/legregister"
	svcmiddleware "zoiko.io/obligations-svc/internal/middleware"
	"zoiko.io/obligations-svc/internal/store"
)

const (
	dlPermit   = "bbbbbbbb-0000-0000-0000-0000000000b1"
	dlDecision = "dddddddd-0000-0000-0000-0000000000d1"
)

type fakePermits struct {
	facts *domain.PermitFacts
	err   error
}

func (f *fakePermits) GetPermitFacts(context.Context, string) (*domain.PermitFacts, error) {
	if f.err != nil {
		return nil, f.err
	}
	c := *f.facts
	return &c, nil
}

type fakeRules struct {
	res   *domain.RuleResolution
	err   error
	calls []jurisdiction.DeadlineRuleRequest
	cal   *domain.CalendarVersion
	calEr error
}

func (f *fakeRules) ResolveDeadlineRule(_ context.Context, r jurisdiction.DeadlineRuleRequest) (*domain.RuleResolution, error) {
	f.calls = append(f.calls, r)
	if f.err != nil {
		return nil, f.err
	}
	c := *f.res
	return &c, nil
}

func (f *fakeRules) GetCalendarVersion(context.Context, string, int) (*domain.CalendarVersion, error) {
	if f.calEr != nil {
		return nil, f.calEr
	}
	c := *f.cal
	return &c, nil
}

type memDeadlineStore struct {
	facts *domain.ApplicabilityFacts
	rows  []*domain.LicenceDeadlineEvaluation
	keys  map[string]string
	recs  int
}

func (m *memDeadlineStore) GetApplicabilityFacts(_ context.Context, _, id string) (*domain.ApplicabilityFacts, error) {
	if m.facts == nil || m.facts.ApplicabilityDecisionID != id {
		return nil, domain.ErrApplicabilityMismatch
	}
	c := *m.facts
	return &c, nil
}

func (m *memDeadlineStore) FindDeadlineEvaluationByKey(_ context.Context, _, key, h string) (*domain.LicenceDeadlineEvaluation, error) {
	for _, e := range m.rows {
		if e.IdempotencyKey == key {
			if m.keys[key] != h {
				return nil, store.ErrLicenceKeyConflict
			}
			return e, nil
		}
	}
	return nil, nil
}

func (m *memDeadlineStore) LatestDeadlineEvaluation(_ context.Context, _, permit string) (*domain.LicenceDeadlineEvaluation, error) {
	var head *domain.LicenceDeadlineEvaluation
	for _, e := range m.rows {
		if e.PermitID == permit {
			head = e
		}
	}
	return head, nil
}

func (m *memDeadlineStore) RecordDeadlineEvaluation(ctx context.Context, tenant string, p domain.RecordDeadlineParams) (*domain.LicenceDeadlineEvaluation, bool, error) {
	head, _ := m.LatestDeadlineEvaluation(ctx, tenant, p.PermitID)
	seq := 0
	if head != nil {
		seq = head.Sequence
	}
	if seq != p.ExpectedVersion {
		return nil, false, domain.ErrDeadlineVersionConflict
	}
	if head != nil && head.ContentHash == p.Outcome.ContentHash {
		c := *head
		c.Unchanged = true
		return &c, false, nil
	}
	m.recs++
	o := p.Outcome
	e := &domain.LicenceDeadlineEvaluation{EvaluationID: "aaaaaaaa-0000-0000-0000-00000000000" + string(rune('0'+len(m.rows)+1)), TenantID: tenant,
		LegalEntityID: p.LegalEntityID, PermitID: p.PermitID, Sequence: seq + 1, Result: o.Result, Certified: o.Result == domain.DeadlineCertified,
		Reasons: o.Reasons, ActionRequired: o.Action, Resolution: o.Resolution, DueInstant: o.DueInstant, ContentHash: o.ContentHash,
		ChangeReasons: domain.DeadlineChangeReasons(head, p.Inputs, o), IdempotencyKey: p.IdempotencyKey, Adjustments: o.Adjustments}
	if head != nil {
		id := head.EvaluationID
		e.PredecessorID = &id
	}
	if o.Result == domain.DeadlineCertified {
		rh := o.Resolution.RuleHash
		e.RuleHash = &rh
		e.CalculationReceipt = o.Receipt
	}
	if p.Inputs.Permit != nil {
		v, s, x := p.Inputs.Permit.PermitVersion, p.Inputs.Permit.Status, p.Inputs.Permit.ExpiryDate
		e.PermitVersion, e.PermitStatus, e.PermitExpiryDate = &v, &s, &x
	}
	if m.keys == nil {
		m.keys = map[string]string{}
	}
	m.keys[p.IdempotencyKey] = p.RequestHash
	m.rows = append(m.rows, e)
	return e, true, nil
}

func (m *memDeadlineStore) GetDeadlineEvaluation(_ context.Context, _, id string) (*domain.LicenceDeadlineEvaluation, error) {
	for _, e := range m.rows {
		if e.EvaluationID == id {
			return e, nil
		}
	}
	return nil, domain.ErrDeadlineEvaluationNotFound
}

func (m *memDeadlineStore) ListDeadlineEvaluations(context.Context, string, string, string, int) ([]*domain.LicenceDeadlineEvaluation, error) {
	return m.rows, nil
}

type dlRig struct {
	*clockRig
	permits *fakePermits
	rules   *fakeRules
	mem     *memDeadlineStore
}

func newDeadlineRig(t *testing.T) *dlRig {
	t.Helper()
	cr := newClockRig(t)
	now := time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)
	m := mag(90)
	rig := &dlRig{clockRig: cr,
		permits: &fakePermits{facts: &domain.PermitFacts{PermitID: dlPermit, PermitVersion: 4, LegalEntityID: licEntity, Jurisdiction: "GB", Status: "ACTIVE", ExpiryDate: "2027-03-31"}},
		rules: &fakeRules{
			res: &domain.RuleResolution{Status: domain.ResolutionResolved, Regime: "GB-TRADE", RuleID: "rule-9", RuleVersion: "2", RuleHash: "sha256:r9v2",
				PackRef: "gb-trade", PackVersion: "1.4.0", AnchorKind: domain.AnchorPermitExpiry, AnchorPrecision: domain.PrecisionDate, Direction: domain.DirectionBefore,
				Magnitude: m, Unit: domain.UnitDays, Convention: domain.ConventionPrevious, CalendarCode: "gb-eng", CalendarVersion: 3, Timezone: "Europe/London",
				CutoffTime: "17:00", EffectiveDate: "2025-01-01", SourceCitation: "Trade Licensing Act s.14", Approver: "counsel-7", Jurisdiction: "GB", Inclusion: "EXCLUSIVE", MonthEnd: "CLAMP_TO_LAST_DAY", CalendarDigest: "sha256:cal3"},
			cal: &domain.CalendarVersion{CalendarCode: "gb-eng", Version: 3, Status: "PUBLISHED", Timezone: "Europe/London", WeekendDays: []int{0, 6}, Holidays: []string{"2026-12-31"}, ContentDigest: "sha256:cal3"}},
		mem: &memDeadlineStore{facts: &domain.ApplicabilityFacts{ApplicabilityDecisionID: dlDecision, Decision: "APPLICABLE", JurisdictionCode: "GB", EntityRef: licEntity,
			SourceRuleRef: "GB_LICENCE_RENEWAL", EffectiveFrom: now.AddDate(-1, 0, 0)}}}
	st := &stubStore{}
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(st, &stubValidator{}, cr.authz, zap.NewNop())
	h.WithLicenceDeadlines(rig.mem, rig.permits, rig.rules, rig.rules, func() time.Time { return now })
	handler.RegisterRoutes(r, h)
	cr.router = r
	return rig
}

func mag(n int) *int { return &n }

func dlBody(extra string) string {
	return `{"legal_entity_id":"` + licEntity + `","permit_id":"` + dlPermit + `","applicability_decision_id":"` + dlDecision + `"` + extra + `}`
}

func (r *dlRig) post(t *testing.T, key, body string) (int, domain.LicenceDeadlineEvaluation, string) {
	t.Helper()
	w := r.do(t, http.MethodPost, "/v1/licence-deadline-evaluations", body, map[string]string{"Idempotency-Key": key})
	var got domain.LicenceDeadlineEvaluation
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	return w.Code, got, w.Body.String()
}

func TestDeadline_CertifiedPathRecordsTheCalculation(t *testing.T) {
	rig := newDeadlineRig(t)
	code, got, body := rig.post(t, "k1", dlBody(""))
	if code != http.StatusCreated || !got.Certified || got.Result != "CERTIFIED" || got.DueInstant == nil || got.DueInstant.Format(time.RFC3339) != "2026-12-30T17:00:00Z" {
		t.Fatalf("expected a certified 201, got %d %s", code, body)
	}
	if got.Sequence != 1 || got.PredecessorID != nil || got.RuleHash == nil || *got.RuleHash != "sha256:r9v2" || got.CalculationReceipt == nil || len(got.Adjustments) != 1 {
		t.Fatalf("record: %s", body)
	}
	// the rule is asked for with the permit's facts and the applicability decision's rule: nothing from the caller
	if len(rig.rules.calls) != 1 || rig.rules.calls[0].Jurisdiction != "GB" || rig.rules.calls[0].ObligationCode != "GB_LICENCE_RENEWAL" || !rig.rules.calls[0].AsOf.Equal(time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("rule request: %+v", rig.rules.calls)
	}
	if code, again, _ := rig.post(t, "k1", dlBody("")); code != http.StatusOK || again.EvaluationID != got.EvaluationID || len(rig.rules.calls) != 1 {
		t.Fatalf("an idempotent replay returns the stored row without asking again: %d", code)
	}
	if code, _, _ := rig.post(t, "k1", dlBody(`,"note":"changed"`)); code != http.StatusConflict {
		t.Fatalf("a reused key with another request is a conflict: %d", code)
	}
}

func TestDeadline_TenantInputCannotOverrideTheClock(t *testing.T) {
	for _, f := range []string{`"due_date":"2026-01-01"`, `"due_at":"2026-01-01T00:00:00Z"`, `"expiry_date":"2030-01-01"`, `"direction":"AFTER"`, `"magnitude":1`,
		`"calendar_code":"x"`, `"timezone":"UTC"`, `"rule_id":"mine"`, `"cutoff_time":"23:59"`, `"as_of":"2020-01-01"`, `"anchor_date":"2026-01-01"`} {
		rig := newDeadlineRig(t)
		code, _, body := rig.post(t, "k", dlBody(","+f))
		if code != http.StatusUnprocessableEntity || !strings.Contains(body, "legal_clock_input_not_accepted") {
			t.Errorf("%s: expected 422 legal_clock_input_not_accepted, got %d %s", f, code, body)
		}
		if rig.mem.recs != 0 || len(rig.rules.calls) != 0 {
			t.Errorf("%s: nothing may be asked or recorded", f)
		}
	}
	// and the preview refuses them too
	rig := newDeadlineRig(t)
	w := rig.do(t, http.MethodPost, "/v1/licence-deadline-evaluations:preview", dlBody(`,"due_date":"2026-01-01"`), nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("preview: %d", w.Code)
	}
	// an unknown member stays a plain 400
	if code, _, _ := rig.post(t, "k", dlBody(`,"surprise":1`)); code != http.StatusBadRequest {
		t.Fatalf("unknown member: %d", code)
	}
}

func TestDeadline_MissingOrAmbiguousInputsGiveNoDeadlineAndAnAction(t *testing.T) {
	cases := map[string]struct {
		prep func(*dlRig)
		want string
		code string
	}{
		"permit not found":      {func(r *dlRig) { r.permits.err = domain.ErrPermitNotFound }, "NOT_CONFIGURED", domain.GapPermitNotFound},
		"permits not connected": {func(r *dlRig) { r.permits.err = domain.ErrPermitFactsNotConfigured }, "NOT_CONFIGURED", domain.GapPermitFactsUnavailable},
		"no expiry":             {func(r *dlRig) { r.permits.facts.ExpiryDate = "" }, "NOT_CONFIGURED", domain.GapPermitExpiryMissing},
		"provisional permit":    {func(r *dlRig) { r.permits.facts.Status = "APPLIED" }, "NOT_CHECKED", domain.GapPermitProvisional},
		"decision unknown":      {func(r *dlRig) { r.mem.facts = nil }, "NOT_CONFIGURED", domain.GapApplicabilityNotFound},
		"decision uncertain":    {func(r *dlRig) { r.mem.facts.Decision = "UNCERTAIN" }, "BLOCKED", domain.GapApplicabilityUncertain},
		"rules not connected":   {func(r *dlRig) { r.rules.err = domain.ErrRuleResolverNotConfigured }, "NOT_CONFIGURED", domain.GapResolverNotConfigured},
		"no certified rule":     {func(r *dlRig) { r.rules.res = &domain.RuleResolution{Status: domain.ResolutionNoRule} }, "NOT_CHECKED", domain.GapNoCertifiedRule},
		"unsupported":           {func(r *dlRig) { r.rules.res = &domain.RuleResolution{Status: domain.ResolutionUnsupported} }, "NOT_CHECKED", domain.GapJurisdictionUnsupported},
		"pack not certified":    {func(r *dlRig) { r.rules.res = &domain.RuleResolution{Status: domain.ResolutionPackNotCertfied} }, "NOT_CHECKED", domain.GapPackNotCertified},
		"ambiguous":             {func(r *dlRig) { r.rules.res = &domain.RuleResolution{Status: domain.ResolutionAmbiguous} }, "BLOCKED", domain.GapRuleAmbiguous},
		"direction not stated":  {func(r *dlRig) { r.rules.res.Direction = "" }, "NOT_CONFIGURED", domain.GapRuleFieldMissing},
		"approver not stated":   {func(r *dlRig) { r.rules.res.Approver = "" }, "NOT_CONFIGURED", domain.GapRuleFieldMissing},
		"calendar not found":    {func(r *dlRig) { r.rules.calEr = domain.ErrCalendarNotFound }, "NOT_CONFIGURED", domain.GapCalendarNotFound},
		"calendar draft":        {func(r *dlRig) { r.rules.cal.Status = "DRAFT" }, "NOT_CHECKED", domain.GapCalendarNotPublished},
	}
	for name, c := range cases {
		rig := newDeadlineRig(t)
		c.prep(rig)
		code, got, body := rig.post(t, "k", dlBody(""))
		if code != http.StatusCreated || got.Result != c.want || got.Certified || got.DueInstant != nil || got.CalculationReceipt != nil || got.RuleHash != nil || len(got.Adjustments) != 0 {
			t.Errorf("%s: expected an uncertified %s with no clock, got %d %s", name, c.want, code, body)
			continue
		}
		if got.ActionRequired == nil || got.ActionRequired.ActionType == "" || !strings.Contains(body, c.code) {
			t.Errorf("%s: expected an assigned action and reason %s: %s", name, c.code, body)
		}
	}
	// no applicability decision named at all
	rig := newDeadlineRig(t)
	body := `{"legal_entity_id":"` + licEntity + `","permit_id":"` + dlPermit + `"}`
	if code, got, _ := rig.post(t, "k", body); code != http.StatusCreated || got.Result != "NOT_CONFIGURED" || got.DueInstant != nil {
		t.Fatalf("no decision: %d %+v", code, got)
	}
}

func TestDeadline_JurisdictionInputsAreClassifiedThreeWays(t *testing.T) {
	// 1. syntactically invalid identifier -> 422, nothing recorded or asked
	rig := newDeadlineRig(t)
	if code, _, body := rig.post(t, "k", dlBody(`,"jurisdiction":"united kingdom"`)); code != http.StatusUnprocessableEntity || !strings.Contains(body, "invalid_jurisdiction_identifier") || rig.mem.recs != 0 {
		t.Fatalf("invalid identifier: %d %s", code, body)
	}
	rig.permits.facts.Jurisdiction = "UK-LONDON"
	if code, _, body := rig.post(t, "k2", dlBody("")); code != http.StatusUnprocessableEntity || !strings.Contains(body, "invalid_jurisdiction_identifier") {
		t.Fatalf("a malformed jurisdiction in the register is also refused: %d %s", code, body)
	}
	// a well-formed assertion that contradicts the permit is a 422 too
	rig = newDeadlineRig(t)
	if code, _, body := rig.post(t, "k", dlBody(`,"jurisdiction":"FR"`)); code != http.StatusUnprocessableEntity || !strings.Contains(body, "jurisdiction_mismatch") {
		t.Fatalf("mismatch: %d %s", code, body)
	}

	// 2. well-formed, no certified pack -> NOT_CHECKED, recorded, not an error
	rig = newDeadlineRig(t)
	rig.rules.res = &domain.RuleResolution{Status: domain.ResolutionNoRule}
	code, got, _ := rig.post(t, "k", dlBody(`,"jurisdiction":"GB"`))
	if code != http.StatusCreated || got.Result != domain.DeadlineNotChecked || got.Certified {
		t.Fatalf("no certified pack must be NOT_CHECKED: %d %+v", code, got)
	}

	// 3. dependency unavailable -> 503 on the protected action, nothing recorded
	for _, err := range []error{domain.ErrJurisdictionServiceUnavailable, legregister.ErrRegisterUnavailable} {
		rig = newDeadlineRig(t)
		rig.rules.err = err
		if err == legregister.ErrRegisterUnavailable {
			rig.rules.err, rig.permits.err = nil, err
		}
		if code, _, body := rig.post(t, "k", dlBody("")); code != http.StatusServiceUnavailable || !strings.Contains(body, "rules_dependency_unavailable") || rig.mem.recs != 0 {
			t.Fatalf("outage %v: %d %s", err, code, body)
		}
	}
	rig = newDeadlineRig(t)
	rig.rules.calEr = domain.ErrJurisdictionServiceUnavailable
	if code, _, _ := rig.post(t, "k", dlBody("")); code != http.StatusServiceUnavailable {
		t.Fatalf("calendar outage: %d", code)
	}
	rig = newDeadlineRig(t)
	rig.rules.err = domain.ErrAuthorizationDenied
	if code, _, _ := rig.post(t, "k", dlBody("")); code != http.StatusForbidden {
		t.Fatalf("denied: %d", code)
	}
}

func TestDeadline_PreviewIsNeverCertifiedAndStaysAvailableWhenRulesAreDown(t *testing.T) {
	rig := newDeadlineRig(t)
	w := rig.do(t, http.MethodPost, "/v1/licence-deadline-evaluations:preview", dlBody(""), nil)
	var got domain.LicenceDeadlineEvaluation
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusOK || !got.Preview || got.Certified || got.Result != "PREVIEW_CALCULATED" || got.DueInstant == nil || len(got.Warnings) == 0 || rig.mem.recs != 0 {
		t.Fatalf("preview: %d %s", w.Code, w.Body.String())
	}
	rig.rules.err = domain.ErrJurisdictionServiceUnavailable
	w = rig.do(t, http.MethodPost, "/v1/licence-deadline-evaluations:preview", dlBody(""), nil)
	got = domain.LicenceDeadlineEvaluation{}
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusOK || got.Result != "NOT_CHECKED" || got.Certified || got.DueInstant != nil || !strings.Contains(strings.Join(got.Warnings, " "), "NOTHING WAS CHECKED") {
		t.Fatalf("preview with rules down must warn and never pretend a check: %d %s", w.Code, w.Body.String())
	}
	rig = newDeadlineRig(t)
	if w := rig.do(t, http.MethodPost, "/v1/licence-deadline-evaluations:preview", dlBody(`,"jurisdiction":"x"`), nil); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a malformed jurisdiction is 422 in a preview too: %d", w.Code)
	}
}

func TestDeadline_SuccessorOnExpiryCorrectionAndRuleVersionChangeKeepsHistory(t *testing.T) {
	rig := newDeadlineRig(t)
	_, first, _ := rig.post(t, "k1", dlBody(`,"expected_version":0`))
	if first.Sequence != 1 {
		t.Fatal("first")
	}

	// nothing changed: a re-evaluation is a replay of the head, not a new fact
	code, same, _ := rig.post(t, "k-same", dlBody(`,"expected_version":1`))
	if code != http.StatusOK || !same.Unchanged || same.EvaluationID != first.EvaluationID || len(rig.mem.rows) != 1 {
		t.Fatalf("unchanged: %d %+v", code, same)
	}

	// the permit expiry is corrected in the register
	rig.permits.facts.ExpiryDate, rig.permits.facts.PermitVersion = "2027-06-30", 5
	code, second, body := rig.post(t, "k2", dlBody(`,"expected_version":1,"note":"expiry corrected by authority letter"`))
	if code != http.StatusCreated || second.Sequence != 2 || second.PredecessorID == nil || *second.PredecessorID != first.EvaluationID || !second.Certified {
		t.Fatalf("successor on expiry correction: %d %s", code, body)
	}
	if !contains(second.ChangeReasons, domain.ChangePermitExpiry) || !contains(second.ChangeReasons, domain.ChangePermitVersion) {
		t.Fatalf("change reasons are derived from the data: %v", second.ChangeReasons)
	}
	if second.DueInstant.Equal(*first.DueInstant) {
		t.Fatal("the corrected expiry must move the deadline")
	}

	// the rule pack publishes a new rule version
	rig.rules.res.RuleVersion, rig.rules.res.RuleHash, rig.rules.res.Magnitude = "3", "sha256:r9v3", mag(60)
	code, third, body := rig.post(t, "k3", dlBody(`,"expected_version":2`))
	if code != http.StatusCreated || third.Sequence != 3 || *third.PredecessorID != second.EvaluationID || !contains(third.ChangeReasons, domain.ChangeRuleVersion) || *third.RuleHash != "sha256:r9v3" {
		t.Fatalf("successor on rule version change: %d %s", code, body)
	}

	// history is kept, untouched
	if len(rig.mem.rows) != 3 || *rig.mem.rows[0].RuleHash != "sha256:r9v2" || !rig.mem.rows[0].DueInstant.Equal(*first.DueInstant) || *rig.mem.rows[1].RuleHash != "sha256:r9v2" {
		t.Fatalf("historic evaluations must be kept as they were: %+v", rig.mem.rows)
	}
	// a correction that makes the permit provisional supersedes with an uncertified result, never a stale date
	rig.permits.facts.Status = "PENDING"
	code, fourth, _ := rig.post(t, "k4", dlBody(`,"expected_version":3`))
	if code != http.StatusCreated || fourth.Sequence != 4 || fourth.DueInstant != nil || fourth.Result != "NOT_CHECKED" || rig.mem.rows[2].DueInstant == nil {
		t.Fatalf("status correction: %d %+v", code, fourth)
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestDeadline_StaleExpectedVersionIs409(t *testing.T) {
	rig := newDeadlineRig(t)
	rig.post(t, "k1", dlBody(""))
	rig.permits.facts.ExpiryDate = "2027-06-30"
	for name, v := range map[string]string{"first-writer-lost": `,"expected_version":0`, "future": `,"expected_version":7`} {
		code, _, body := rig.post(t, "k-"+name, dlBody(v))
		if code != http.StatusConflict || !strings.Contains(body, "version_conflict") {
			t.Errorf("%s: expected 409, got %d %s", name, code, body)
		}
	}
	if len(rig.mem.rows) != 1 {
		t.Fatal("a stale write must append nothing")
	}
}

func TestDeadline_EntityMismatchAndNotConfiguredDefaults(t *testing.T) {
	rig := newDeadlineRig(t)
	rig.permits.facts.LegalEntityID = "eeeeeeee-0000-0000-0000-0000000000ff"
	if code, _, body := rig.post(t, "k", dlBody("")); code != http.StatusUnprocessableEntity || !strings.Contains(body, "permit_entity_mismatch") {
		t.Fatalf("entity mismatch: %d %s", code, body)
	}
	// every port left unset is NOT_CONFIGURED, never a guessed clock
	cr := newClockRig(t)
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(&stubStore{}, &stubValidator{}, cr.authz, zap.NewNop())
	h.WithLicenceDeadlines(rig.mem, nil, nil, nil, nil)
	handler.RegisterRoutes(r, h)
	cr.router = r
	w := cr.do(t, http.MethodPost, "/v1/licence-deadline-evaluations", dlBody(""), map[string]string{"Idempotency-Key": "z"})
	var got domain.LicenceDeadlineEvaluation
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusCreated || got.Result != "NOT_CONFIGURED" || got.DueInstant != nil {
		t.Fatalf("unconfigured: %d %s", w.Code, w.Body.String())
	}
}

func TestDeadline_GetAndList(t *testing.T) {
	rig := newDeadlineRig(t)
	_, first, _ := rig.post(t, "k1", dlBody(""))
	if w := rig.do(t, http.MethodGet, "/v1/licence-deadline-evaluations/"+first.EvaluationID, "", nil); w.Code != http.StatusOK {
		t.Fatalf("get: %d", w.Code)
	}
	if w := rig.do(t, http.MethodGet, "/v1/licence-deadline-evaluations?legal_entity_id="+licEntity+"&permit_id="+dlPermit, "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), first.EvaluationID) {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if w := rig.do(t, http.MethodGet, "/v1/licence-deadline-evaluations", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("list needs an entity: %d", w.Code)
	}
}

func TestLegacyLicenceEvaluationsAreMarkedUnverified(t *testing.T) {
	e := domain.LicenceEvaluation{CertificationStatus: domain.CertificationLegacy}
	b, _ := json.Marshal(e)
	if !strings.Contains(string(b), `"certification_status":"LEGACY_UNVERIFIED"`) || !strings.Contains(string(b), `"certified":false`) {
		t.Fatalf("legacy marker: %s", b)
	}
}
