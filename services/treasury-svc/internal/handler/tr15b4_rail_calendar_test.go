package handler_test

// Tracker TR-15b4b (CTO directive ZS-FIN-CTO-003 Q4; SPEC_DEVIATIONS B54): approval and release ask banking-connector-svc's
// certified bank and rail calendar, act on its answer and bind the profile it came from.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

type railQuestion struct{ tenant, corr, bank, ccy, date string }

// fakeRails records each question and answers with answer (default: eligible, due today, guaranteed, under tr15b4Rail).
type fakeRails struct {
	asked  []railQuestion
	answer func(q railQuestion) (*domain.RailEligibility, error)
}

var tr15b4Rail = domain.RailCalendarEvidence{ProfileID: "rp-1", ProfileDigest: "v1:sha256:r1"}

func (f *fakeRails) RailEligibility(_ context.Context, tenantID, corr, bank, ccy, date string) (*domain.RailEligibility, error) {
	q := railQuestion{tenantID, corr, bank, ccy, date}
	f.asked = append(f.asked, q)
	if f.answer != nil {
		return f.answer(q)
	}
	return railAnswer(q, nil), nil
}

// railAnswer is a guaranteed rail on UTC at tr15b4Now: its today is tr15b4Today(), due when asked about that date.
func railAnswer(q railQuestion, edit func(*domain.RailEligibility)) *domain.RailEligibility {
	d := &domain.RailEligibility{Eligible: true, BankIdentifier: q.bank, CurrencyCode: q.ccy, ExecutionDate: q.date, LocalDate: tr15b4Today(),
		DueToday: q.date == tr15b4Today(), ValueDateGuaranteed: true, ProfileID: tr15b4Rail.ProfileID, ProfileDigest: tr15b4Rail.ProfileDigest}
	if edit != nil {
		edit(d)
	}
	return d
}

func answering(edit func(*domain.RailEligibility)) func(railQuestion) (*domain.RailEligibility, error) {
	return func(q railQuestion) (*domain.RailEligibility, error) { return railAnswer(q, edit), nil }
}

// tr15b4Router is the production handler with the given calendar (nil: none) and dispatch policy.
func tr15b4Router(s *mockStore, rails *fakeRails, policy handler.DispatchPolicy, tc handler.TransferClients) chi.Router {
	h := handler.New(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency()).WithDispatchPolicy(policy).
		WithClock(func() time.Time { return tr15b4Now })
	if rails != nil {
		h = h.WithRailCalendar(rails)
	}
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func tr15b4Do(t *testing.T, r http.Handler, method, path, principalID string) (int, string, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("X-Correlation-ID", "corr-77")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	var body struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return rr.Code, body.Error, rr.Body.String()
}

func tr15b4Pending(s *mockStore, valueDate string) *domain.TreasuryTransfer {
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferPendingApproval,
		Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", ValueDate: valueDate})
	return s.transfers["t1"]
}

// tr15b4Now is the handler's clock in these tests (TR-15b4c): 05:00 UTC on 2099-06-15.
var tr15b4Now = time.Date(2099, 6, 15, 5, 0, 0, 0, time.UTC)

func tr15b4Today() string { return tr15b4Now.Format(time.DateOnly) }

// The approval asks about the paying account's bank (trimmed), the transfer's currency and its value date, as the
// tenant, with the request's correlation id, and binds the profile that answered. A future date is approvable.
func TestTR15b4b_ApprovalAsksTheCalendarAndBindsIt(t *testing.T) {
	future := tr15b4Now.AddDate(0, 0, 9).Format(time.DateOnly)
	s := newMockStore()
	tr15b4Pending(s, future)
	s.bankAccounts["acct-src-t1"].BankIdentifier = "  BANKTEST01 "
	rails := &fakeRails{}
	code, e, body := tr15b4Do(t, tr15b4Router(s, rails, allowDispatch{}, &mockTransferClients{}), http.MethodPost, "/v1/treasury/transfers/t1/approve", "checker-1")
	if code != http.StatusOK {
		t.Fatalf("approve: %d %s %s", code, e, body)
	}
	if len(rails.asked) != 1 || rails.asked[0] != (railQuestion{"tenant-abc", "corr-77", "BANKTEST01", "USD", future}) {
		t.Fatalf("asked %+v", rails.asked)
	}
	if got := s.transfers["t1"]; got.Status != domain.TransferApproved || got.ApprovalRail() != tr15b4Rail || got.DispatchRail().Bound() {
		t.Fatalf("approved %+v", got)
	}
	var tr domain.TreasuryTransfer
	_ = json.Unmarshal([]byte(body), &tr)
	if tr.ApprovalRailProfileID != tr15b4Rail.ProfileID || tr.ApprovalRailProfileDigest != tr15b4Rail.ProfileDigest {
		t.Fatalf("response %s", body)
	}
}

// Each refusal is answered with its own code and nothing is approved. "Could not be checked" is 503, not a refusal.
func TestTR15b4b_ApprovalRefusals(t *testing.T) {
	refused := func(reason string) func(railQuestion) (*domain.RailEligibility, error) {
		return answering(func(d *domain.RailEligibility) { d.Eligible, d.Reason = false, reason })
	}
	cases := map[string]struct {
		answer func(railQuestion) (*domain.RailEligibility, error)
		code   int
		err    string
	}{
		"not guaranteed": {answering(func(d *domain.RailEligibility) { d.ValueDateGuaranteed = false }), http.StatusConflict, "value_date_not_guaranteed"},
		"unreachable":    {func(railQuestion) (*domain.RailEligibility, error) { return nil, domain.ErrRailCalendarUnavailable }, http.StatusServiceUnavailable, "rail_calendar_unavailable"},
		"other error":    {func(railQuestion) (*domain.RailEligibility, error) { return nil, errors.New("boom") }, http.StatusServiceUnavailable, "rail_calendar_unavailable"},
		"another bank":   {answering(func(d *domain.RailEligibility) { d.BankIdentifier = "OTHER" }), http.StatusServiceUnavailable, "rail_calendar_unavailable"},
		"no profile":     {answering(func(d *domain.RailEligibility) { d.ProfileDigest = "" }), http.StatusServiceUnavailable, "rail_calendar_unavailable"},
		"odd reason":     {refused("try_tomorrow"), http.StatusServiceUnavailable, "rail_calendar_unavailable"},
	}
	for _, reason := range []string{"calendar_unknown", "calendar_ambiguous", "date_not_covered", "date_in_past", "non_business_day", "cutoff_passed", "cutoff_unresolvable"} {
		cases[reason] = struct {
			answer func(railQuestion) (*domain.RailEligibility, error)
			code   int
			err    string
		}{refused(reason), http.StatusConflict, "rail_" + reason}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr15b4Pending(s, tr15b4Today())
			rails := &fakeRails{answer: tc.answer}
			code, e, body := tr15b4Do(t, tr15b4Router(s, rails, allowDispatch{}, &mockTransferClients{}), http.MethodPost, "/v1/treasury/transfers/t1/approve", "checker-1")
			if code != tc.code || e != tc.err || len(rails.asked) != 1 {
				t.Fatalf("%d %s (%d asked) %s, want %d %s", code, e, len(rails.asked), body, tc.code, tc.err)
			}
			if got := s.transfers["t1"]; got.Status != domain.TransferPendingApproval || got.CheckerPrincipalID != "" || got.ApprovalRail().Bound() {
				t.Fatalf("a refused approval changed the transfer: %+v", got)
			}
		})
	}
}

// Without a calendar, a value date or a bank identifier there is nothing to check against: cutoff_unverified, and the
// calendar is not asked. The store's own refusals come first and ask nothing.
func TestTR15b4b_ApprovalWithNothingToCheck(t *testing.T) {
	passed := tr15b4Now.AddDate(0, 0, -2).Format(time.DateOnly) // past in every time zone
	for name, tc := range map[string]struct {
		edit     func(s *mockStore, tr *domain.TreasuryTransfer)
		noRails  bool
		by, code string
		status   int
	}{
		"no calendar":       {noRails: true, by: "checker-1", code: "cutoff_unverified", status: http.StatusConflict},
		"no value date":     {edit: func(_ *mockStore, tr *domain.TreasuryTransfer) { tr.ValueDate = "" }, by: "checker-1", code: "cutoff_unverified", status: http.StatusConflict},
		"no bank":           {edit: func(s *mockStore, _ *domain.TreasuryTransfer) { s.bankAccounts["acct-src-t1"].BankIdentifier = " " }, by: "checker-1", code: "cutoff_unverified", status: http.StatusConflict},
		"self approval":     {by: "maker-1", code: "self_approval_forbidden", status: http.StatusForbidden},
		"value date passed": {edit: func(_ *mockStore, tr *domain.TreasuryTransfer) { tr.ValueDate = passed }, by: "checker-1", code: "value_date_passed", status: http.StatusConflict},
		"not pending":       {edit: func(_ *mockStore, tr *domain.TreasuryTransfer) { tr.Status = domain.TransferApproved }, by: "checker-1", code: "invalid_transition", status: http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr := tr15b4Pending(s, tr15b4Today())
			if tc.edit != nil {
				tc.edit(s, tr)
			}
			rails := &fakeRails{}
			use := rails
			if tc.noRails {
				use = nil
			}
			code, e, body := tr15b4Do(t, tr15b4Router(s, use, allowDispatch{}, &mockTransferClients{}), http.MethodPost, "/v1/treasury/transfers/t1/approve", tc.by)
			if code != tc.status || e != tc.code || len(rails.asked) != 0 {
				t.Fatalf("%d %s (%d asked) %s, want %d %s", code, e, len(rails.asked), body, tc.status, tc.code)
			}
			if s.transfers["t1"].ApprovalRail().Bound() {
				t.Fatal("a calendar was bound")
			}
		})
	}
}

// tr15b4Releasable is an approved sweep whose type, fee policy and approval calendar are in order, due today.
func tr15b4Releasable(s *mockStore) *domain.TreasuryTransfer {
	tr15Approved(s, tr15b4Today(), "fund payroll")
	tr := s.transfers["t1"]
	tr.TransferType, tr.SourceTypeEnablementID, tr.FeePolicyID = domain.TransferTypeSweep, "en-a", "fp-a"
	tr.ApprovalRailProfileID, tr.ApprovalRailProfileDigest = "rp-0", "v1:sha256:r0"
	s.types.rows = []*domain.TransferTypeEnablement{{EnablementID: "en-a", Status: domain.TypeEnablementActive}}
	s.fees.rows = []*domain.FeePolicy{{PolicyID: "fp-a", Status: domain.FeePolicyActive, EffectiveFrom: "2000-01-01", EffectiveTo: "2999-12-31"}}
	return tr
}

// The release asks again and goes only when the date is due today in the rail's time zone, before its cut-off, value
// date guaranteed; the profile in force now is recorded beside the approval's (a superseding one included).
func TestTR15b4b_ReleaseAsksAgainAndRecordsTheCalendar(t *testing.T) {
	s := newMockStore()
	tr15b4Releasable(s)
	rails := &fakeRails{}
	tc := &capturingTransferClients{}
	r := tr15b4Router(s, nil, handler.NewTypeRegisterDispatchPolicy(s, rails), tc)
	code, e, body := tr15b4Do(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", "executor-1")
	if code != http.StatusOK {
		t.Fatalf("execute: %d %s %s", code, e, body)
	}
	if len(rails.asked) != 1 || rails.asked[0] != (railQuestion{"tenant-abc", "corr-77", "BANKTEST01", "USD", tr15b4Today()}) {
		t.Fatalf("asked %+v", rails.asked)
	}
	got := s.transfers["t1"]
	if tc.lastFingerprint == "" || got.Status == domain.TransferApproved || got.DispatchRail() != tr15b4Rail || got.ApprovalRail() != (domain.RailCalendarEvidence{ProfileID: "rp-0", ProfileDigest: "v1:sha256:r0"}) {
		t.Fatalf("released %+v (sent %v)", got, tc.lastFingerprint != "")
	}
	// the read models show both
	code, _, body = tr15b4Do(t, r, http.MethodGet, "/v1/treasury/transfers/t1/execution", "viewer-1")
	var ex struct {
		Rail *domain.RailCalendarEvidence `json:"rail_calendar"`
	}
	if _ = json.Unmarshal([]byte(body), &ex); code != http.StatusOK || ex.Rail == nil || *ex.Rail != tr15b4Rail {
		t.Fatalf("execution read: %d %s", code, body)
	}
	code, _, body = tr15b4Do(t, r, http.MethodGet, "/v1/treasury/transfers/t1/approval", "viewer-1")
	if _ = json.Unmarshal([]byte(body), &ex); code != http.StatusOK || ex.Rail == nil || ex.Rail.ProfileID != "rp-0" {
		t.Fatalf("approval read: %d %s", code, body)
	}
}

func TestTR15b4b_ReleaseRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(tr *domain.TreasuryTransfer)
		answer func(railQuestion) (*domain.RailEligibility, error)
		noAsk  bool
		status int
		code   string
	}{
		// a rail west of UTC-5: still the 14th there
		"not due today in the rail's zone": {answer: answering(func(d *domain.RailEligibility) { d.DueToday, d.LocalDate = false, "2099-06-14" }), status: http.StatusConflict, code: "execution_date_not_today"},
		"cut-off passed":                   {answer: answering(func(d *domain.RailEligibility) { d.Eligible, d.Reason = false, "cutoff_passed" }), status: http.StatusConflict, code: "rail_cutoff_passed"},
		"holiday": {answer: answering(func(d *domain.RailEligibility) {
			d.Eligible, d.Reason, d.NonBusiness = false, "non_business_day", "HOLIDAY"
		}), status: http.StatusConflict, code: "rail_non_business_day"},
		"stale calendar": {answer: answering(func(d *domain.RailEligibility) { d.Eligible, d.Reason = false, "date_not_covered" }), status: http.StatusConflict, code: "rail_date_not_covered"},
		"not guaranteed": {answer: answering(func(d *domain.RailEligibility) { d.ValueDateGuaranteed = false }), status: http.StatusConflict, code: "value_date_not_guaranteed"},
		"unavailable": {answer: func(railQuestion) (*domain.RailEligibility, error) {
			return nil, fmt.Errorf("%w: 503", domain.ErrRailCalendarUnavailable)
		}, status: http.StatusServiceUnavailable, code: "rail_calendar_unavailable"},
		// an approval from before TR-15b4b (or around the service) relied on no calendar: re-approve
		"approval bound none": {edit: func(tr *domain.TreasuryTransfer) { tr.ApprovalRailProfileID, tr.ApprovalRailProfileDigest = "", "" }, noAsk: true, status: http.StatusConflict, code: "rail_calendar_not_bound"},
		"approval half bound": {edit: func(tr *domain.TreasuryTransfer) { tr.ApprovalRailProfileDigest = "" }, noAsk: true, status: http.StatusConflict, code: "rail_calendar_not_bound"},
		// the type register is checked first
		"type revoked": {edit: func(tr *domain.TreasuryTransfer) { tr.SourceTypeEnablementID = "" }, noAsk: true, status: http.StatusConflict, code: "transfer_type_revoked"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr := tr15b4Releasable(s)
			if tc.edit != nil {
				tc.edit(tr)
			}
			rails := &fakeRails{answer: tc.answer}
			clients := &capturingTransferClients{}
			code, e, body := tr15b4Do(t, tr15b4Router(s, nil, handler.NewTypeRegisterDispatchPolicy(s, rails), clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", "executor-1")
			if code != tc.status || e != tc.code {
				t.Fatalf("%d %s %s, want %d %s", code, e, body, tc.status, tc.code)
			}
			if asked := len(rails.asked); (tc.noAsk && asked != 0) || (!tc.noAsk && asked != 1) {
				t.Fatalf("asked %d times", asked)
			}
			if got := s.transfers["t1"]; got.Status != domain.TransferApproved || got.DispatchRail().Bound() || clients.lastFingerprint != "" || len(s.liquidityChecks) != 0 {
				t.Fatalf("a refused release moved on: %+v", got)
			}
		})
	}
	// the policy without a calendar: nothing is released
	s := newMockStore()
	tr15b4Releasable(s)
	if code, e, _ := tr15b4Do(t, tr15b4Router(s, nil, handler.NewTypeRegisterDispatchPolicy(s, nil), &capturingTransferClients{}), http.MethodPost, "/v1/treasury/transfers/t1/execute", "executor-1"); code != http.StatusConflict || e != "cutoff_unverified" {
		t.Fatalf("no calendar: %d %s", code, e)
	}
}

// Before any calendar answered, the read models say so.
func TestTR15b4b_ReadModelsWithoutACalendar(t *testing.T) {
	s := newMockStore()
	tr15b4Pending(s, tr15b4Today())
	r := tr15b4Router(s, &fakeRails{}, allowDispatch{}, &mockTransferClients{})
	for _, path := range []string{"/v1/treasury/transfers/t1/approval", "/v1/treasury/transfers/t1/execution"} {
		code, _, body := tr15b4Do(t, r, http.MethodGet, path, "viewer-1")
		var m map[string]any
		_ = json.Unmarshal([]byte(body), &m)
		if v, ok := m["rail_calendar"]; code != http.StatusOK || !ok || v != nil {
			t.Fatalf("%s: %d %s", path, code, body)
		}
	}
}
