package handler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/middleware"
)

// Tracker PC-06 (SPEC_DEVIATIONS A3): an accrual or prepayment schedule's terms change only through an amendment a second
// person approves; a schedule with recognized periods is re-spread only for a change in estimate (PC-06a); recognition waits while an amendment is
// pending. The stub below mirrors the store's rules so the handler's wiring can be tested; the rules themselves are tested
// against Postgres in internal/store/pc06_schedule_amendment_integration_test.go.

// stubSchedule is the part of either schedule kind the amendment rules read and write.
type stubSchedule struct {
	status          *string
	total           *float64
	periodCount     *int
	scheduleVersion *int
	version         *int64
	recognized      map[string]int // fiscal period -> schedule version it was computed from
	amendable       [2]string
	notFound        error
	invalid         error
	// PC-06a: the first period, and the recognized amounts the re-spread preserves.
	start           string
	recognizedCents []domain.RecognizedPeriod
}

func (s *stubStore) stubScheduleOf(kind, id string) (stubSchedule, bool) {
	if kind == domain.ScheduleKindPrepayment {
		p, ok := s.prepaymentSchedules[id]
		if !ok {
			return stubSchedule{notFound: domain.ErrPrepaymentNotFound}, false
		}
		rec := map[string]int{}
		var cents []domain.RecognizedPeriod
		for _, i := range s.prepaymentRecognitions[id] {
			rec[i.FiscalPeriod] = i.ScheduleVersion
			cents = append(cents, domain.RecognizedPeriod{Period: i.FiscalPeriod, Cents: int64(math.Round(i.RecognizedAmount * 100))})
		}
		return stubSchedule{&p.Status, &p.TotalAmount, &p.PeriodCount, &p.ScheduleVersion, &p.Version, rec,
			[2]string{domain.PrepaymentStatusApproved, domain.PrepaymentStatusActive}, domain.ErrPrepaymentNotFound, domain.ErrInvalidPrepaymentTransition,
			p.StartFiscalPeriod, cents}, true
	}
	a, ok := s.schedules[id]
	if !ok {
		return stubSchedule{notFound: domain.ErrAccrualNotFound}, false
	}
	rec := map[string]int{}
	var cents []domain.RecognizedPeriod
	for _, i := range s.recognitions[id] {
		rec[i.FiscalPeriod] = i.ScheduleVersion
		cents = append(cents, domain.RecognizedPeriod{Period: i.FiscalPeriod, Cents: int64(math.Round(i.RecognizedAmount * 100))})
	}
	return stubSchedule{&a.Status, &a.TotalAmount, &a.PeriodCount, &a.ScheduleVersion, &a.Version, rec,
		[2]string{domain.AccrualStatusApproved, domain.AccrualStatusActive}, domain.ErrAccrualNotFound, domain.ErrInvalidAccrualTransition,
		a.StartFiscalPeriod, cents}, true
}

func stubScheduleVersionOf(v int) int {
	if v < 1 {
		return 1
	}
	return v
}

func (s *stubStore) pendingAmendmentOf(scheduleID string) bool {
	for _, a := range s.amendments {
		if a.ScheduleID == scheduleID && a.Status == domain.AmendmentStatusPendingApproval {
			return true
		}
	}
	return false
}

func (s *stubStore) RequestScheduleAmendment(ctx context.Context, a *domain.ScheduleAmendment, key, hash string) (bool, error) {
	s.correlations = append(s.correlations, middleware.CorrelationIDFromContext(ctx))
	s.actors = append(s.actors, "request:"+a.ProposedByPrincipalID)
	command := "RequestAccrualAmendment"
	if a.ScheduleKind == domain.ScheduleKindPrepayment {
		command = "RequestPrepaymentModification"
	}
	if id, replay, err := s.lookupClaim(key, command, hash); err != nil || replay {
		if replay {
			*a = *s.amendments[id]
		}
		return replay, err
	}
	sch, ok := s.stubScheduleOf(a.ScheduleKind, a.ScheduleID)
	if !ok {
		return false, sch.notFound
	}
	if err := stubExpectedVersion(ctx, *sch.version); err != nil {
		return false, err
	}
	if *sch.status != sch.amendable[0] && *sch.status != sch.amendable[1] {
		return false, sch.invalid
	}
	if a.ChangeClass == "" {
		a.ChangeClass = domain.ChangeClassUnspecified
	}
	if _, err := stubRespread(sch, a.ChangeClass, a.TotalAmount, a.PeriodCount); err != nil {
		return false, err
	}
	if s.pendingAmendmentOf(a.ScheduleID) {
		return false, domain.ErrScheduleAmendmentPending
	}
	a.Status = domain.AmendmentStatusPendingApproval
	a.FromScheduleVersion = stubScheduleVersionOf(*sch.scheduleVersion)
	a.PreviousTotalAmount, a.PreviousPeriodCount = *sch.total, *sch.periodCount
	if s.amendments == nil {
		s.amendments = map[string]*domain.ScheduleAmendment{}
	}
	stored := *a
	s.amendments[a.AmendmentID] = &stored
	s.recordClaim(key, command, hash, a.AmendmentID)
	return false, nil
}

func (s *stubStore) pendingAmendment(kind, scheduleID, amendmentID string) (stubSchedule, *domain.ScheduleAmendment, error) {
	sch, ok := s.stubScheduleOf(kind, scheduleID)
	if !ok {
		return sch, nil, sch.notFound
	}
	cur, ok := s.amendments[amendmentID]
	if !ok || cur.ScheduleID != scheduleID {
		return sch, nil, domain.ErrScheduleAmendmentNotFound
	}
	if cur.Status != domain.AmendmentStatusPendingApproval {
		return sch, nil, domain.ErrScheduleAmendmentNotPending
	}
	return sch, cur, nil
}

func (s *stubStore) ApproveScheduleAmendment(ctx context.Context, kind, scheduleID, amendmentID, principalID, note string, now time.Time,
	a *domain.ScheduleAmendment, key, hash string) (bool, error) {
	s.correlations = append(s.correlations, middleware.CorrelationIDFromContext(ctx))
	if id, replay, err := s.lookupClaim(key, "ApproveScheduleAmendment", hash); err != nil || replay {
		if replay {
			*a = *s.amendments[id]
		}
		return replay, err
	}
	sch, cur, err := s.pendingAmendment(kind, scheduleID, amendmentID)
	if err != nil {
		return false, err
	}
	if cur.ProposedByPrincipalID == principalID {
		return false, domain.ErrSelfApproval
	}
	if *sch.status != sch.amendable[0] && *sch.status != sch.amendable[1] {
		return false, sch.invalid
	}
	if stubScheduleVersionOf(*sch.scheduleVersion) != cur.FromScheduleVersion {
		return false, domain.ErrScheduleAmendmentStale
	}
	rs, err := stubRespread(sch, cur.ChangeClass, cur.TotalAmount, cur.PeriodCount)
	if err != nil {
		return false, err
	}
	cur.RecognizedAmount = float64(rs.RecognizedCents) / 100
	cur.RecognizedPeriods, cur.EligiblePeriods = rs.RecognizedPeriods, rs.EligiblePeriods
	next := cur.FromScheduleVersion + 1
	cur.Status, cur.DecidedByPrincipalID, cur.DecidedAt, cur.ResultingScheduleVersion = domain.AmendmentStatusApproved, &principalID, &now, &next
	if note != "" {
		cur.DecisionReason = &note
	}
	*sch.total, *sch.periodCount, *sch.scheduleVersion = cur.TotalAmount, cur.PeriodCount, next
	*sch.version = stubVersionOf(*sch.version) + 1
	*a = *cur
	s.recordClaim(key, "ApproveScheduleAmendment", hash, amendmentID)
	return false, nil
}

func (s *stubStore) RejectScheduleAmendment(ctx context.Context, kind, scheduleID, amendmentID, principalID, reason string, now time.Time,
	a *domain.ScheduleAmendment, key, hash string) (bool, error) {
	if id, replay, err := s.lookupClaim(key, "RejectScheduleAmendment", hash); err != nil || replay {
		if replay {
			*a = *s.amendments[id]
		}
		return replay, err
	}
	_, cur, err := s.pendingAmendment(kind, scheduleID, amendmentID)
	if err != nil {
		return false, err
	}
	cur.Status, cur.DecidedByPrincipalID, cur.DecidedAt, cur.DecisionReason = domain.AmendmentStatusRejected, &principalID, &now, &reason
	*a = *cur
	s.recordClaim(key, "RejectScheduleAmendment", hash, amendmentID)
	return false, nil
}

func (s *stubStore) ListScheduleAmendments(_ context.Context, kind, scheduleID string) ([]domain.ScheduleAmendment, error) {
	out := []domain.ScheduleAmendment{}
	for _, a := range s.amendments {
		if a.ScheduleKind == kind && a.ScheduleID == scheduleID {
			out = append(out, *a)
		}
	}
	return out, nil
}

func (s *stubStore) ScheduleRecognitionBlocker(_ context.Context, kind, scheduleID, fiscalPeriod string) error {
	sch, ok := s.stubScheduleOf(kind, scheduleID)
	if !ok {
		return nil
	}
	if _, replay := sch.recognized[fiscalPeriod]; replay {
		return nil
	}
	if s.pendingAmendmentOf(scheduleID) {
		return domain.ErrScheduleAmendmentPending
	}
	basis, _ := s.ScheduleSpreadBasis(context.Background(), kind, scheduleID, stubScheduleVersionOf(*sch.scheduleVersion))
	for period, v := range sch.recognized {
		if stubScheduleVersionOf(v) != stubScheduleVersionOf(*sch.scheduleVersion) {
			if basis != nil {
				if state, _ := basis.PeriodState(period); state == domain.SpreadPeriodRecognizedBefore {
					continue
				}
			}
			return domain.ErrScheduleSpreadUndecided
		}
	}
	return nil
}

// stubRespread mirrors the store's respreadFor, without closed periods (the store test covers those).
func stubRespread(sch stubSchedule, changeClass string, total float64, periodCount int) (domain.Respread, error) {
	if len(sch.recognizedCents) == 0 {
		return domain.Respread{}, nil
	}
	if changeClass != domain.ChangeClassEstimate {
		return domain.Respread{}, domain.ErrScheduleChangeRoutedToController
	}
	horizon, err := domain.SchedulePeriods(sch.start, periodCount)
	if err != nil {
		return domain.Respread{}, err
	}
	return domain.ComputeRespread(int64(math.Round(total*100)), horizon, sch.recognizedCents, nil)
}

// ScheduleSpreadBasis mirrors the store: the approved amendment that produced scheduleVersion, when it re-spread.
func (s *stubStore) ScheduleSpreadBasis(_ context.Context, kind, scheduleID string, scheduleVersion int) (*domain.SpreadBasis, error) {
	for _, a := range s.amendments {
		if a.ScheduleKind == kind && a.ScheduleID == scheduleID && a.Status == domain.AmendmentStatusApproved &&
			a.ResultingScheduleVersion != nil && *a.ResultingScheduleVersion == scheduleVersion && len(a.EligiblePeriods) > 0 {
			return &domain.SpreadBasis{ScheduleVersion: scheduleVersion, RecognizedPeriods: a.RecognizedPeriods,
				EligiblePeriods: a.EligiblePeriods, RemainingCents: int64(math.Round((a.TotalAmount - a.RecognizedAmount) * 100))}, nil
		}
	}
	return nil, nil
}

func pc06Do(r chi.Router, path string, body any, principal, key, ifMatch string) *httptest.ResponseRecorder {
	return doReqIfMatch(r, http.MethodPost, path, body, principal, testTenantID, key, ifMatch)
}

func pc06Decode(t *testing.T, rr *httptest.ResponseRecorder) domain.ScheduleAmendment {
	t.Helper()
	var a domain.ScheduleAmendment
	if err := json.NewDecoder(rr.Body).Decode(&a); err != nil {
		t.Fatalf("decode amendment: %v (%s)", err, rr.Body.String())
	}
	return a
}

func pc06ErrorCode(rr *httptest.ResponseRecorder) string {
	var body map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	code, _ := body["error_code"].(string)
	return code
}

// The full request -> approve path for both kinds, through the HTTP edge.
func TestPC06_AmendmentWaitsForAnIndependentApprover(t *testing.T) {
	for _, kind := range []string{domain.ScheduleKindAccrual, domain.ScheduleKindPrepayment} {
		t.Run(kind, func(t *testing.T) {
			s := newStubStore()
			r := newRouter(s, &stubAuthZ{}, &stubClients{})
			base, requestPath := "/v1/accruals/", "/amend"
			var id string
			var terms func() (float64, int, int, int64)
			if kind == domain.ScheduleKindPrepayment {
				base, requestPath = "/v1/prepayments/", "/modify"
				id = createApprovedPrepayment(t, s, r, 1200, 12, "2026-01")
				terms = func() (float64, int, int, int64) {
					p := s.prepaymentSchedules[id]
					return p.TotalAmount, p.PeriodCount, p.ScheduleVersion, stubVersionOf(p.Version)
				}
			} else {
				id = createApprovedAccrual(t, s, r, 1200, 12, "2026-01")
				terms = func() (float64, int, int, int64) {
					a := s.schedules[id]
					return a.TotalAmount, a.PeriodCount, a.ScheduleVersion, stubVersionOf(a.Version)
				}
			}
			_, _, _, v := terms()
			ifMatch := fmt.Sprintf(`"%d"`, v)
			body := map[string]any{"total_amount": 2400, "period_count": 12, "reason": "auditor revised the fee"}

			rr := pc06Do(r, base+id+requestPath, body, "preparer-1", "k-req", ifMatch)
			if rr.Code != http.StatusAccepted {
				t.Fatalf("request: %d %s", rr.Code, rr.Body.String())
			}
			a := pc06Decode(t, rr)
			if a.Status != domain.AmendmentStatusPendingApproval || a.FromScheduleVersion != 1 || a.PreviousTotalAmount != 1200 || a.TotalAmount != 2400 {
				t.Fatalf("pending amendment: %+v", a)
			}
			if total, _, _, _ := terms(); total != 1200 {
				t.Fatalf("a request must not change the schedule: total %v", total)
			}
			// A retry of the request replays it; a second request while one is pending is refused.
			if rr := pc06Do(r, base+id+requestPath, body, "preparer-1", "k-req", ifMatch); rr.Code != http.StatusAccepted || pc06Decode(t, rr).AmendmentID != a.AmendmentID {
				t.Fatalf("request retry must replay: %d", rr.Code)
			}
			if rr := pc06Do(r, base+id+requestPath, map[string]any{"total_amount": 1800, "period_count": 12, "reason": "x"}, "preparer-2", "k-req2", ifMatch); rr.Code != http.StatusConflict || pc06ErrorCode(rr) != "schedule_amendment_pending" {
				t.Fatalf("second pending request: %d %s", rr.Code, rr.Body.String())
			}
			// Recognition waits while the amendment is pending.
			if rr := doReq(r, http.MethodPost, base+id+"/recognize", map[string]string{"fiscal_period": "2026-01"}, "runner-1"); rr.Code != http.StatusConflict || pc06ErrorCode(rr) != "schedule_amendment_pending" {
				t.Fatalf("recognition while pending: %d %s", rr.Code, rr.Body.String())
			}
			// The requester cannot approve their own amendment.
			approve := base + id + "/amendments/" + a.AmendmentID + "/approve"
			if rr := pc06Do(r, approve, nil, "preparer-1", "k-self", ""); rr.Code != http.StatusForbidden {
				t.Fatalf("self-approval: %d %s", rr.Code, rr.Body.String())
			}
			rr = pc06Do(r, approve, map[string]string{"reason": "agreed with the engagement letter"}, "approver-2", "k-approve", "")
			if rr.Code != http.StatusOK {
				t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
			}
			got := pc06Decode(t, rr)
			if got.Status != domain.AmendmentStatusApproved || got.ResultingScheduleVersion == nil || *got.ResultingScheduleVersion != 2 ||
				got.DecidedByPrincipalID == nil || *got.DecidedByPrincipalID != "approver-2" {
				t.Fatalf("approved: %+v", got)
			}
			if total, count, sv, _ := terms(); total != 2400 || count != 12 || sv != 2 {
				t.Fatalf("schedule after approval: %v %d v%d", total, count, sv)
			}
			// An approval retried replays; deciding again under a new key is refused.
			if rr := pc06Do(r, approve, map[string]string{"reason": "agreed with the engagement letter"}, "approver-2", "k-approve", ""); rr.Code != http.StatusOK {
				t.Fatalf("approve retry: %d %s", rr.Code, rr.Body.String())
			}
			if rr := pc06Do(r, base+id+"/amendments/"+a.AmendmentID+"/reject", map[string]string{"reason": "late"}, "approver-3", "k-late", ""); rr.Code != http.StatusConflict || pc06ErrorCode(rr) != "schedule_amendment_not_pending" {
				t.Fatalf("decide twice: %d %s", rr.Code, rr.Body.String())
			}
			// Recognition resumes, on the new terms, and records the version it used.
			if rr := doReq(r, http.MethodPost, base+id+"/recognize", map[string]string{"fiscal_period": "2026-01"}, "runner-1"); rr.Code != http.StatusCreated {
				t.Fatalf("recognition after approval: %d %s", rr.Code, rr.Body.String())
			} else {
				var inst map[string]any
				_ = json.Unmarshal(rr.Body.Bytes(), &inst)
				if inst["recognized_amount"] != float64(200) || inst["schedule_version"] != float64(2) {
					t.Fatalf("recognized on the new terms: %v", inst)
				}
			}
			// The version history lists the amendment.
			lrr := doReq(r, http.MethodGet, base+id+"/amendments", nil, "viewer-1")
			var list []domain.ScheduleAmendment
			if lrr.Code != http.StatusOK || json.Unmarshal(lrr.Body.Bytes(), &list) != nil || len(list) != 1 || list[0].Status != domain.AmendmentStatusApproved {
				t.Fatalf("history: %d %s", lrr.Code, lrr.Body.String())
			}
			// Once a period is recognized, only a change in estimate re-spreads it; an unclassified change goes to the
			// Controller (PC-06a).
			_, _, _, v = terms()
			if rr := pc06Do(r, base+id+requestPath, body, "preparer-1", "k-after", fmt.Sprintf(`"%d"`, v)); rr.Code != http.StatusUnprocessableEntity || pc06ErrorCode(rr) != "routed_to_controller" {
				t.Fatalf("amend after recognition: %d %s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestPC06_RejectNeedsAReasonAndLeavesTheTerms(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	id := createApprovedAccrual(t, s, r, 900, 3, "2026-01")
	ifMatch := fmt.Sprintf(`"%d"`, stubVersionOf(s.schedules[id].Version))
	rr := pc06Do(r, "/v1/accruals/"+id+"/amend", map[string]any{"total_amount": 1200, "period_count": 4, "reason": "scope grew"}, "preparer-1", "k1", ifMatch)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("request: %d %s", rr.Code, rr.Body.String())
	}
	a := pc06Decode(t, rr)
	reject := "/v1/accruals/" + id + "/amendments/" + a.AmendmentID + "/reject"
	if rr := pc06Do(r, reject, map[string]string{"reason": "  "}, "approver-1", "k2", ""); rr.Code != http.StatusBadRequest {
		t.Fatalf("reject without reason: %d %s", rr.Code, rr.Body.String())
	}
	// The requester may withdraw their own request (rejecting changes nothing).
	rr = pc06Do(r, reject, map[string]string{"reason": "raised in error"}, "preparer-1", "k3", "")
	if rr.Code != http.StatusOK || pc06Decode(t, rr).Status != domain.AmendmentStatusRejected {
		t.Fatalf("reject: %d %s", rr.Code, rr.Body.String())
	}
	if sch := s.schedules[id]; sch.TotalAmount != 900 || sch.PeriodCount != 3 {
		t.Fatalf("a rejected amendment must not change the schedule: %+v", sch)
	}
	// The schedule can be amended again, and recognized.
	if rr := doReq(r, http.MethodPost, "/v1/accruals/"+id+"/recognize", map[string]string{"fiscal_period": "2026-01"}, "runner-1"); rr.Code != http.StatusCreated {
		t.Fatalf("recognition after rejection: %d %s", rr.Code, rr.Body.String())
	}
}

func TestPC06_RequestValidationAndAuthorization(t *testing.T) {
	s := newStubStore()
	id := createApprovedAccrual(t, s, newRouter(s, &stubAuthZ{}, &stubClients{}), 900, 3, "2026-01")
	r := checklistRouterWithClients(s, &actionAuthZ{deny: map[string]bool{"ACCRUAL_APPROVE": true}}, &stubClients{})
	ifMatch := fmt.Sprintf(`"%d"`, stubVersionOf(s.schedules[id].Version))
	path := "/v1/accruals/" + id + "/amend"
	cases := []struct {
		name string
		body map[string]any
		key  string
		ifm  string
		want int
	}{
		{"no reason", map[string]any{"total_amount": 1200, "period_count": 3}, "a1", ifMatch, http.StatusBadRequest},
		{"zero total", map[string]any{"total_amount": 0, "period_count": 3, "reason": "r"}, "a2", ifMatch, http.StatusBadRequest},
		{"negative total", map[string]any{"total_amount": -5, "period_count": 3, "reason": "r"}, "a3", ifMatch, http.StatusBadRequest},
		{"zero periods", map[string]any{"total_amount": 1200, "period_count": 0, "reason": "r"}, "a4", ifMatch, http.StatusBadRequest},
		{"no idempotency key", map[string]any{"total_amount": 1200, "period_count": 3, "reason": "r"}, "", ifMatch, http.StatusBadRequest},
		{"no If-Match", map[string]any{"total_amount": 1200, "period_count": 3, "reason": "r"}, "a5", "", http.StatusPreconditionRequired},
		{"stale If-Match", map[string]any{"total_amount": 1200, "period_count": 3, "reason": "r"}, "a6", `"99"`, http.StatusPreconditionFailed},
	}
	for _, c := range cases {
		if rr := pc06Do(r, path, c.body, "preparer-1", c.key, c.ifm); rr.Code != c.want {
			t.Errorf("%s: got %d want %d (%s)", c.name, rr.Code, c.want, rr.Body.String())
		}
	}
	if len(s.amendments) != 0 {
		t.Fatalf("refused requests must record nothing: %d", len(s.amendments))
	}
	if rr := pc06Do(r, "/v1/accruals/missing/amend", map[string]any{"total_amount": 1, "period_count": 1, "reason": "r"}, "preparer-1", "a7", ifMatch); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown schedule: %d", rr.Code)
	}
	rr := pc06Do(r, path, map[string]any{"total_amount": 1200, "period_count": 3, "reason": "r"}, "preparer-1", "a8", ifMatch)
	a := pc06Decode(t, rr)
	// Approval needs the approve permission, not the amend one.
	if rr := pc06Do(r, "/v1/accruals/"+id+"/amendments/"+a.AmendmentID+"/approve", nil, "approver-1", "a9", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("approve without ACCRUAL_APPROVE: %d %s", rr.Code, rr.Body.String())
	}
	// An amendment id from another schedule is not found under this one.
	other := createApprovedAccrual(t, s, newRouter(s, &stubAuthZ{}, &stubClients{}), 500, 2, "2026-01")
	if rr := pc06Do(newRouter(s, &stubAuthZ{}, &stubClients{}), "/v1/accruals/"+other+"/amendments/"+a.AmendmentID+"/reject", map[string]string{"reason": "r"}, "approver-1", "a10", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("amendment under the wrong schedule: %d %s", rr.Code, rr.Body.String())
	}
	// The same key reused for a different request body is a conflict, never a replay.
	if rr := pc06Do(r, path, map[string]any{"total_amount": 1500, "period_count": 3, "reason": "r"}, "preparer-1", "a8", ifMatch); rr.Code != http.StatusConflict {
		t.Fatalf("key reuse: %d %s", rr.Code, rr.Body.String())
	}
}

// A period recognized under replaced terms (only a recognition in flight across an approval can produce one) blocks further
// recognition of that schedule; a replay of the period itself still answers.
func TestPC06_RecognitionUnderReplacedTermsBlocksTheRest(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	id := createApprovedPrepayment(t, s, r, 1200, 12, "2026-01")
	s.prepaymentSchedules[id].ScheduleVersion = 2
	s.prepaymentRecognitions[id] = []domain.PrepaymentRecognitionInstance{{RecognitionInstanceID: "ri-1", ScheduleID: id, FiscalPeriod: "2026-01", RecognizedAmount: 100, ScheduleVersion: 1}}
	rr := doReq(r, http.MethodPost, "/v1/prepayments/"+id+"/recognize", map[string]string{"fiscal_period": "2026-02"}, "runner-1")
	if rr.Code != http.StatusConflict || pc06ErrorCode(rr) != "schedule_spread_undecided" {
		t.Fatalf("recognition after a superseded one: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(r, http.MethodPost, "/v1/prepayments/"+id+"/recognize", map[string]string{"fiscal_period": "2026-01"}, "runner-1"); rr.Code != http.StatusOK {
		t.Fatalf("a replay of the recorded period must still answer: %d %s", rr.Code, rr.Body.String())
	}
}
