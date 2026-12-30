package handler_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"testing"

	"zoiko.io/financial-close-svc/internal/domain"
)

// Tracker PC-06a (CTO directive ZS-FIN-CTO-003 Q13): a change in estimate after recognition began preserves the recognized
// periods and spreads the revised total less what was recognized evenly over the remaining periods, the last absorbing the
// rounding residual. The directive's own example: 2,400 total, 300 recognized, 9 periods left -> eight of 233.33 and 233.36.
func TestPC06a_ChangeInEstimateReSpreadsTheRemainingPeriods(t *testing.T) {
	for _, kind := range []string{domain.ScheduleKindAccrual, domain.ScheduleKindPrepayment} {
		t.Run(kind, func(t *testing.T) {
			s := newStubStore()
			c := &stubClients{}
			r := newRouter(s, &stubAuthZ{}, c)
			base, requestPath := "/v1/accruals/", "/amend"
			var id string
			var version func() int64
			var instances func() int
			var status func() string
			if kind == domain.ScheduleKindPrepayment {
				base, requestPath = "/v1/prepayments/", "/modify"
				id = createApprovedPrepayment(t, s, r, 1200, 12, "2026-01")
				version = func() int64 { return stubVersionOf(s.prepaymentSchedules[id].Version) }
				instances = func() int { return len(s.prepaymentRecognitions[id]) }
				status = func() string { return s.prepaymentSchedules[id].Status }
			} else {
				id = createApprovedAccrual(t, s, r, 1200, 12, "2026-01")
				version = func() int64 { return stubVersionOf(s.schedules[id].Version) }
				instances = func() int { return len(s.recognitions[id]) }
				status = func() string { return s.schedules[id].Status }
			}
			recognize := func(period string) (int, float64) {
				rr := doReq(r, http.MethodPost, base+id+"/recognize", map[string]string{"fiscal_period": period}, "runner-1")
				var inst map[string]any
				_ = json.Unmarshal(rr.Body.Bytes(), &inst)
				amount, _ := inst["recognized_amount"].(float64)
				return rr.Code, amount
			}
			for _, p := range []string{"2026-01", "2026-02", "2026-03"} {
				if code, amount := recognize(p); code != http.StatusCreated || amount != 100 {
					t.Fatalf("recognize %s on the original terms: %d %v", p, code, amount)
				}
			}

			body := map[string]any{"total_amount": 2400, "period_count": 12, "reason": "volume forecast revised", "change_class": "ESTIMATE_CHANGE"}
			rr := pc06Do(r, base+id+requestPath, body, "preparer-1", "k-req", fmt.Sprintf(`"%d"`, version()))
			if rr.Code != http.StatusAccepted {
				t.Fatalf("request: %d %s", rr.Code, rr.Body.String())
			}
			a := pc06Decode(t, rr)
			if a.ChangeClass != domain.ChangeClassEstimate {
				t.Fatalf("change class recorded: %q", a.ChangeClass)
			}
			// The class is part of what the key binds: the same key with another class is a conflict, not a replay.
			other := map[string]any{"total_amount": 2400, "period_count": 12, "reason": "volume forecast revised", "change_class": "POLICY_CHANGE"}
			if rr := pc06Do(r, base+id+requestPath, other, "preparer-1", "k-req", fmt.Sprintf(`"%d"`, version())); rr.Code != http.StatusConflict {
				t.Fatalf("same key, other class: %d %s", rr.Code, rr.Body.String())
			}
			rr = pc06Do(r, base+id+"/amendments/"+a.AmendmentID+"/approve", nil, "approver-2", "k-approve", "")
			if rr.Code != http.StatusOK {
				t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
			}
			a = pc06Decode(t, rr)
			if a.RecognizedAmount != 300 || len(a.RecognizedPeriods) != 3 || len(a.EligiblePeriods) != 9 || a.EligiblePeriods[0] != "2026-04" {
				t.Fatalf("approved re-spread: %+v", a)
			}

			// A recognized period is a replay with the amount it was posted at, not a new share of the re-spread.
			if code, amount := recognize("2026-02"); code != http.StatusOK || amount != 100 || c.lastPostedAmount != 100 {
				t.Fatalf("replay of a preserved period: %d %v (journal %v)", code, amount, c.lastPostedAmount)
			}
			sum := 300.0
			for i := 4; i <= 12; i++ {
				p := fmt.Sprintf("2026-%02d", i)
				want := 233.33
				if i == 12 {
					want = 233.36
				}
				code, amount := recognize(p)
				if code != http.StatusCreated || amount != want || c.lastPostedAmount != want {
					t.Fatalf("recognize %s: %d %v (journal %v), want %v", p, code, amount, c.lastPostedAmount, want)
				}
				sum += amount
			}
			if math.Round(sum*100) != 240000 {
				t.Fatalf("preserved + re-spread = %.2f, want the revised total 2400.00", sum)
			}
			if instances() != 12 || status() != "COMPLETED" {
				t.Fatalf("after the last eligible period: %d instances, status %s", instances(), status())
			}
		})
	}
}

// A re-spread skips nothing silently: a period outside it is out of range.
func TestPC06a_PeriodOutsideTheReSpreadIsOutOfRange(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	id := createApprovedAccrual(t, s, r, 600, 6, "2026-01")
	if rr := doReq(r, http.MethodPost, "/v1/accruals/"+id+"/recognize", map[string]string{"fiscal_period": "2026-01"}, "runner-1"); rr.Code != http.StatusCreated {
		t.Fatalf("recognize: %d %s", rr.Code, rr.Body.String())
	}
	rr := pc06Do(r, "/v1/accruals/"+id+"/amend", map[string]any{"total_amount": 400, "period_count": 3, "reason": "shorter", "change_class": "ESTIMATE_CHANGE"},
		"preparer-1", "k1", fmt.Sprintf(`"%d"`, stubVersionOf(s.schedules[id].Version)))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("request: %d %s", rr.Code, rr.Body.String())
	}
	a := pc06Decode(t, rr)
	if rr := pc06Do(r, "/v1/accruals/"+id+"/amendments/"+a.AmendmentID+"/approve", nil, "approver-2", "k2", ""); rr.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
	}
	// 400 - 100 over 2026-02 and 2026-03: 150 each; 2026-04 is beyond the revised three periods.
	if rr := doReq(r, http.MethodPost, "/v1/accruals/"+id+"/recognize", map[string]string{"fiscal_period": "2026-04"}, "runner-1"); rr.Code != http.StatusUnprocessableEntity || pc06ErrorCode(rr) != "period_out_of_range" {
		t.Fatalf("beyond the horizon: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReq(r, http.MethodPost, "/v1/accruals/"+id+"/recognize", map[string]string{"fiscal_period": "2026-03"}, "runner-1"); rr.Code != http.StatusCreated {
		t.Fatalf("eligible period: %d %s", rr.Code, rr.Body.String())
	} else {
		var inst map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &inst)
		if inst["recognized_amount"] != float64(150) {
			t.Fatalf("eligible amount: %v", inst)
		}
	}
}

// change_class is validated at the edge.
func TestPC06a_UnknownChangeClassIsRefused(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	id := createApprovedAccrual(t, s, r, 600, 6, "2026-01")
	rr := pc06Do(r, "/v1/accruals/"+id+"/amend", map[string]any{"total_amount": 700, "period_count": 6, "reason": "x", "change_class": "WHIM"},
		"preparer-1", "k1", fmt.Sprintf(`"%d"`, stubVersionOf(s.schedules[id].Version)))
	if rr.Code != http.StatusBadRequest || pc06ErrorCode(rr) != "invalid_change_class" {
		t.Fatalf("unknown class: %d %s", rr.Code, rr.Body.String())
	}
}

// A re-spread that skipped a closed period completes the schedule once its own periods are recognized, not at period_count.
func TestPC06a_ScheduleCompletesOnTheReSpreadsPeriods(t *testing.T) {
	for _, kind := range []string{domain.ScheduleKindAccrual, domain.ScheduleKindPrepayment} {
		t.Run(kind, func(t *testing.T) {
			s := newStubStore()
			r := newRouter(s, &stubAuthZ{}, &stubClients{})
			base := "/v1/accruals/"
			var id string
			var status func() string
			if kind == domain.ScheduleKindPrepayment {
				base = "/v1/prepayments/"
				id = createApprovedPrepayment(t, s, r, 400, 4, "2026-01")
				status = func() string { return s.prepaymentSchedules[id].Status }
			} else {
				id = createApprovedAccrual(t, s, r, 400, 4, "2026-01")
				status = func() string { return s.schedules[id].Status }
			}
			if rr := doReq(r, http.MethodPost, base+id+"/recognize", map[string]string{"fiscal_period": "2026-01"}, "runner-1"); rr.Code != http.StatusCreated {
				t.Fatalf("recognize: %d %s", rr.Code, rr.Body.String())
			}
			// As the store records it when 2026-02 was closed at approval: 2026-03 and 2026-04 carry 500 - 100.
			v := 2
			decider := "approver-2"
			if kind == domain.ScheduleKindPrepayment {
				s.prepaymentSchedules[id].ScheduleVersion, s.prepaymentSchedules[id].TotalAmount = 2, 500
			} else {
				s.schedules[id].ScheduleVersion, s.schedules[id].TotalAmount = 2, 500
			}
			s.amendments = map[string]*domain.ScheduleAmendment{"a-1": {
				AmendmentID: "a-1", ScheduleKind: kind, ScheduleID: id, Status: domain.AmendmentStatusApproved,
				TotalAmount: 500, PeriodCount: 4, ChangeClass: domain.ChangeClassEstimate, ResultingScheduleVersion: &v, DecidedByPrincipalID: &decider,
				RecognizedAmount: 100, RecognizedPeriods: []string{"2026-01"}, EligiblePeriods: []string{"2026-03", "2026-04"},
			}}
			if rr := doReq(r, http.MethodPost, base+id+"/recognize", map[string]string{"fiscal_period": "2026-02"}, "runner-1"); rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("the skipped period: %d %s", rr.Code, rr.Body.String())
			}
			for _, p := range []string{"2026-03", "2026-04"} {
				if rr := doReq(r, http.MethodPost, base+id+"/recognize", map[string]string{"fiscal_period": p}, "runner-1"); rr.Code != http.StatusCreated {
					t.Fatalf("recognize %s: %d %s", p, rr.Code, rr.Body.String())
				}
			}
			if st := status(); st != "COMPLETED" {
				t.Fatalf("status after the re-spread's last period: %s", st)
			}
		})
	}
}
