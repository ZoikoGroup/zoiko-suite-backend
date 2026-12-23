package handler_test

// Tracker PC-03d (ACC-09): every allocation fact an execution or reprocess publishes carries the same correlation id
// (the caller's, else one minted for the request) and the principal who ran it.

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/financial-close-svc/internal/domain"
)

func TestPC03d_AllocationFactsShareTheRequestsCorrelationAndActor(t *testing.T) {
	t.Run("execution: calculated, posted and activated under the caller's id", func(t *testing.T) {
		s := newStubStore()
		cl := &stubClients{trialBalances: map[string]float64{"5000-ITSharedCost": 1000.00}}
		r := newRouter(s, &stubAuthZ{}, cl)
		ruleID := createApprovedAllocationRule(t, s, cl, r, evenDrivers())
		s.allocationEvents = nil
		rr := pc03bReq(r, "/v1/allocation-runs/", domain.ExecuteAllocationRequest{RuleID: ruleID, FiscalPeriod: "2026-01"}, "executor-1", "", "", "corr-exec")
		if rr.Code != http.StatusCreated {
			t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
		}
		want := "[calculated:corr-exec:executor-1 posted:corr-exec:executor-1 activate:corr-exec:executor-1]"
		if fmt.Sprint(s.allocationEvents) != want {
			t.Fatalf("allocation writes %v, want %s", s.allocationEvents, want)
		}
	})

	t.Run("no caller id: one minted id for the whole execution", func(t *testing.T) {
		s := newStubStore()
		cl := &stubClients{trialBalances: map[string]float64{"5000-ITSharedCost": 1000.00}}
		r := newRouter(s, &stubAuthZ{}, cl)
		ruleID := createApprovedAllocationRule(t, s, cl, r, evenDrivers())
		s.allocationEvents = nil
		rr := pc03bReq(r, "/v1/allocation-runs/", domain.ExecuteAllocationRequest{RuleID: ruleID, FiscalPeriod: "2026-01"}, "executor-1", "", "", "")
		if rr.Code != http.StatusCreated {
			t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
		}
		ids := map[string]bool{}
		for _, e := range s.allocationEvents {
			parts := strings.Split(e, ":")
			if len(parts) != 3 || parts[1] == "" {
				t.Fatalf("write without a correlation id: %q", e)
			}
			ids[parts[1]] = true
		}
		if len(s.allocationEvents) != 3 || len(ids) != 1 {
			t.Fatalf("writes %v: want three sharing one minted id", s.allocationEvents)
		}
	})

	t.Run("no caller id on a failed execution: calculated and failed share one minted id", func(t *testing.T) {
		s := newStubStore()
		cl := &stubClients{trialBalances: map[string]float64{"5000-ITSharedCost": 1000.00}, postAllocationErr: errors.New("ledger down")}
		r := newRouter(s, &stubAuthZ{}, cl)
		ruleID := createApprovedAllocationRule(t, s, cl, r, evenDrivers())
		s.allocationEvents = nil
		if rr := pc03bReq(r, "/v1/allocation-runs/", domain.ExecuteAllocationRequest{RuleID: ruleID, FiscalPeriod: "2026-01"}, "executor-1", "", "", ""); rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("execute with the ledger down: %d %s", rr.Code, rr.Body.String())
		}
		if len(s.allocationEvents) != 2 {
			t.Fatalf("writes %v", s.allocationEvents)
		}
		calc, failed := strings.Split(s.allocationEvents[0], ":"), strings.Split(s.allocationEvents[1], ":")
		if calc[0] != "calculated" || failed[0] != "failed" || calc[1] == "" || calc[1] != failed[1] {
			t.Fatalf("writes %v: want calculated and failed under one minted id", s.allocationEvents)
		}
	})

	t.Run("failed posting, then reprocess", func(t *testing.T) {
		s := newStubStore()
		cl := &stubClients{trialBalances: map[string]float64{"5000-ITSharedCost": 1000.00}, postAllocationErr: errors.New("ledger down")}
		r := newRouter(s, &stubAuthZ{}, cl)
		ruleID := createApprovedAllocationRule(t, s, cl, r, evenDrivers())
		s.allocationEvents = nil
		rr := pc03bReq(r, "/v1/allocation-runs/", domain.ExecuteAllocationRequest{RuleID: ruleID, FiscalPeriod: "2026-01"}, "executor-1", "", "", "corr-1")
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("execute with the ledger down: %d %s", rr.Code, rr.Body.String())
		}
		if fmt.Sprint(s.allocationEvents) != "[calculated:corr-1:executor-1 failed:corr-1:executor-1]" {
			t.Fatalf("writes %v", s.allocationEvents)
		}
		var runID string
		for id := range s.allocationRuns {
			runID = id
		}
		cl.postAllocationErr = nil
		s.allocationEvents = nil
		rr = pc03bReq(r, "/v1/allocation-runs/"+runID+"/reprocess", struct{}{}, "executor-2", "", "", "corr-2")
		if rr.Code != http.StatusOK {
			t.Fatalf("reprocess: %d %s", rr.Code, rr.Body.String())
		}
		if fmt.Sprint(s.allocationEvents) != "[posted:corr-2:executor-2 activate:corr-2:executor-2]" {
			t.Fatalf("reprocess writes %v", s.allocationEvents)
		}
		// The rule's first posted run was the reprocess, so that is when it became ACTIVE.
		if rule := s.allocationRules[ruleID]; rule.Status != domain.AllocationRuleStatusActive {
			t.Fatalf("rule after its first successful reprocess: %s, want ACTIVE", rule.Status)
		}
	})
}
