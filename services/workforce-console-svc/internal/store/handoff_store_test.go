//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/store"
)

const emp = "11111111-1111-4111-8111-111111111111"

// completedAction takes an action through the whole register path (assign,
// start, submit with evidence, a second person completes it) and returns it
// COMPLETED, with the employee link a handoff needs.
func completedAction(t *testing.T, s *store.PgStore, tenant, typ, ref string) *domain.Action {
	t.Helper()
	a := newAction("E1", typ, ref, "", nil)
	e := emp
	a.EmployeeID = &e
	mustRegister(t, s, tenant, a)
	ctx := tctx(tenant)
	step := func(actor string, req domain.TransitionRequest) {
		t.Helper()
		if _, err := s.Transition(ctx, a.ActionID, req, meta(actor)); err != nil {
			t.Fatalf("transition to %s: %v", req.NextState, err)
		}
	}
	if _, err := s.Assign(ctx, a.ActionID, domain.AssignRequest{ExpectedVersion: 1, AssignedTo: "ann"}, meta("ann")); err != nil {
		t.Fatal(err)
	}
	step("ann", domain.TransitionRequest{ExpectedVersion: 2, NextState: domain.StateInProgress})
	step("ann", domain.TransitionRequest{ExpectedVersion: 3, NextState: domain.StateWaitingReview, EvidenceRef: "vault:1"})
	step("bob", domain.TransitionRequest{ExpectedVersion: 4, NextState: domain.StateCompleted, Reason: "verified"})
	got, err := s.GetAction(ctx, a.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func handoffReq(a *domain.Action) domain.CreateHandoffRequest {
	return domain.CreateHandoffRequest{ActionID: a.ActionID, Destination: domain.DestinationPayroll, Version: a.RowVersion}
}

func TestHandoffIsBoundToTheCompletionAndLeavesTheActionAlone(t *testing.T) {
	s, _ := setup(t)
	a := completedAction(t, s, "T1", "ONBOARDING", "onb-1")
	res, err := s.CreateHandoff(tctx("T1"), handoffReq(a), meta("hr"))
	if err != nil {
		t.Fatal(err)
	}
	h := res.Handoff
	if h.State != domain.HandoffPending || h.Attempts != 1 || h.RowVersion != 1 {
		t.Fatalf("a new handoff is pending, attempt 1, version 1: %+v", h)
	}
	// The handoff names the receipt that recorded the HR decision.
	rs, _, _ := s.ListReceipts(tctx("T1"), a.ActionID, 0, 50)
	last := rs[len(rs)-1]
	if last.ToState != domain.StateCompleted || h.SourceEventID != last.ReceiptID {
		t.Fatalf("source_event_id %s must be the completion receipt %s", h.SourceEventID, last.ReceiptID)
	}
	// HR completion is a separate fact: the action did not change.
	after, _ := s.GetAction(tctx("T1"), a.ActionID)
	if after.State != domain.StateCompleted || after.RowVersion != a.RowVersion {
		t.Fatal("a handoff must not touch the action it came from")
	}
	// The request is announced, with identifiers and states only.
	var got []store.OutboxRecord
	_ = s.ClaimOutbox(context.Background(), 100, func(r []store.OutboxRecord) error { got = r; return nil })
	var evt *store.OutboxRecord
	for i := range got {
		if got[i].EventType == "workforce.handoff.requested" {
			evt = &got[i]
		}
	}
	if evt == nil {
		t.Fatalf("no handoff.requested event in %d events", len(got))
	}
	if evt.Key != h.HandoffID {
		t.Fatal("handoff events are keyed by handoff id")
	}
	var env struct {
		TenantID string         `json:"tenant_id"`
		Payload  map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(evt.Body, &env); err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"title", "reason", "evidence_ref", "name", "email"} {
		if _, ok := env.Payload[banned]; ok {
			t.Fatalf("the event must not carry %q", banned)
		}
	}
	if env.Payload["employee_id"] != emp || env.Payload["destination"] != "PAYROLL" || env.Payload["handoff_id"] != h.HandoffID {
		t.Fatalf("payload lacks what the consumer needs: %v", env.Payload)
	}
}

func TestHandoffRefusals(t *testing.T) {
	s, _ := setup(t)
	ctx := tctx("T1")
	open := mustRegister(t, s, "T1", func() *domain.Action {
		a := newAction("E1", "ONBOARDING", "open-1", "", nil)
		e := emp
		a.EmployeeID = &e
		return a
	}())
	check := func(name string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", name, err, want)
		}
	}
	_, err := s.CreateHandoff(ctx, domain.CreateHandoffRequest{ActionID: open.ActionID, Destination: domain.DestinationPayroll, Version: 1}, meta("hr"))
	check("not completed", err, domain.ErrActionNotCompleted)

	hrCase := completedAction(t, s, "T1", "HR_CASE", "case-1")
	_, err = s.CreateHandoff(ctx, handoffReq(hrCase), meta("hr"))
	check("hr case", err, domain.ErrNotHandoffType)

	a := completedAction(t, s, "T1", "LEAVE", "leave-1")
	stale := handoffReq(a)
	stale.Version--
	_, err = s.CreateHandoff(ctx, stale, meta("hr"))
	check("stale version", err, domain.ErrVersionConflict)

	wrong := handoffReq(a)
	wrong.SourceEventID = uuid.NewString()
	_, err = s.CreateHandoff(ctx, wrong, meta("hr"))
	check("wrong source event", err, domain.ErrSourceEventMismatch)

	_, err = s.CreateHandoff(ctx, domain.CreateHandoffRequest{ActionID: uuid.NewString(), Destination: domain.DestinationPayroll, Version: 1}, meta("hr"))
	check("unknown action", err, domain.ErrNotFound)

	if _, err = s.CreateHandoff(ctx, handoffReq(a), meta("hr")); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateHandoff(ctx, handoffReq(a), meta("hr"))
	check("second handoff for the same action", err, domain.ErrHandoffExists)

	// No refusal wrote an event: only the one successful handoff did.
	var n int
	_ = s.ClaimOutbox(context.Background(), 200, func(r []store.OutboxRecord) error {
		for _, x := range r {
			if x.EventType == "workforce.handoff.requested" {
				n++
			}
		}
		return nil
	})
	if n != 1 {
		t.Fatalf("expected exactly 1 handoff.requested event, got %d", n)
	}
}

func TestHandoffCreateIsIdempotent(t *testing.T) {
	s, _ := setup(t)
	ctx := tctx("T1")
	a := completedAction(t, s, "T1", "ONBOARDING", "onb-1")
	m := meta("hr")
	first, err := s.CreateHandoff(ctx, handoffReq(a), m)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.CreateHandoff(ctx, handoffReq(a), m)
	if err != nil || !again.Replayed || again.Receipt.ReceiptID != first.Receipt.ReceiptID {
		t.Fatalf("the same key replays the original: %+v %v", again, err)
	}
	other := completedAction(t, s, "T1", "LEAVE", "leave-2")
	if _, err := s.CreateHandoff(ctx, handoffReq(other), m); !errors.Is(err, domain.ErrIdempotencyReuse) {
		t.Fatalf("a key reused for another action is refused: %v", err)
	}
}

func TestAcknowledgeAndRetryCycle(t *testing.T) {
	s, _ := setup(t)
	ctx := tctx("T1")
	a := completedAction(t, s, "T1", "ONBOARDING", "onb-1")
	created, err := s.CreateHandoff(ctx, handoffReq(a), meta("hr"))
	if err != nil {
		t.Fatal(err)
	}
	id := created.Handoff.HandoffID

	// The requester cannot answer their own handoff.
	_, err = s.Acknowledge(ctx, id, domain.AcknowledgeRequest{ExpectedVersion: 1, Outcome: domain.OutcomeAccepted}, meta("hr"))
	if !errors.Is(err, domain.ErrSelfAcknowledge) {
		t.Fatalf("self acknowledge: %v", err)
	}
	// A stale version is refused and nothing changes.
	_, err = s.Acknowledge(ctx, id, domain.AcknowledgeRequest{ExpectedVersion: 7, Outcome: domain.OutcomeAccepted}, meta("svc-payroll"))
	if !errors.Is(err, domain.ErrVersionConflict) {
		t.Fatalf("stale ack: %v", err)
	}

	// The consumer rejects: the handoff shows it, the action stays COMPLETED.
	rej, err := s.Acknowledge(ctx, id, domain.AcknowledgeRequest{ExpectedVersion: 1, Outcome: domain.OutcomeRejected, ReasonCode: "WORKER_CONTEXT_INVALID"}, meta("svc-payroll"))
	if err != nil {
		t.Fatal(err)
	}
	if rej.Handoff.State != domain.HandoffRejected || rej.Handoff.ReasonCode == nil || *rej.Handoff.ReasonCode != "WORKER_CONTEXT_INVALID" || rej.Handoff.RowVersion != 2 {
		t.Fatalf("rejected handoff: %+v", rej.Handoff)
	}
	act, _ := s.GetAction(ctx, a.ActionID)
	if act.State != domain.StateCompleted {
		t.Fatal("a downstream rejection must not undo HR completion (AT-14)")
	}
	// A rejected handoff is not answered again until it is retried.
	_, err = s.Acknowledge(ctx, id, domain.AcknowledgeRequest{ExpectedVersion: 2, Outcome: domain.OutcomeAccepted}, meta("svc-payroll"))
	if !errors.Is(err, domain.ErrHandoffTransition) {
		t.Fatalf("answering a rejected handoff: %v", err)
	}

	// Retry: back to pending, attempt 2, announced afresh.
	retried, err := s.RetryHandoff(ctx, id, domain.RetryRequest{ExpectedVersion: 2}, meta("hr"))
	if err != nil {
		t.Fatal(err)
	}
	h := retried.Handoff
	if h.State != domain.HandoffPending || h.Attempts != 2 || h.RowVersion != 3 || h.ReasonCode != nil {
		t.Fatalf("retried handoff: %+v", h)
	}
	// A pending handoff cannot be retried.
	if _, err = s.RetryHandoff(ctx, id, domain.RetryRequest{ExpectedVersion: 3}, meta("hr")); !errors.Is(err, domain.ErrHandoffTransition) {
		t.Fatalf("retrying a pending handoff: %v", err)
	}

	// The consumer accepts, and replaying the same answer returns the original.
	m := meta("svc-payroll")
	ok, err := s.Acknowledge(ctx, id, domain.AcknowledgeRequest{ExpectedVersion: 3, Outcome: domain.OutcomeAccepted, AckRef: "payroll-worker-context"}, m)
	if err != nil {
		t.Fatal(err)
	}
	if ok.Handoff.State != domain.HandoffAcknowledged || ok.Handoff.AcknowledgedBy == nil || *ok.Handoff.AcknowledgedBy != "svc-payroll" || ok.Handoff.AcknowledgedAt == nil {
		t.Fatalf("acknowledged handoff: %+v", ok.Handoff)
	}
	replay, err := s.Acknowledge(ctx, id, domain.AcknowledgeRequest{ExpectedVersion: 3, Outcome: domain.OutcomeAccepted, AckRef: "payroll-worker-context"}, m)
	if err != nil || !replay.Replayed || replay.Receipt.ReceiptID != ok.Receipt.ReceiptID {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	// Acknowledged is final.
	if _, err = s.RetryHandoff(ctx, id, domain.RetryRequest{ExpectedVersion: 4}, meta("hr")); !errors.Is(err, domain.ErrHandoffTransition) {
		t.Fatalf("retrying an acknowledged handoff: %v", err)
	}

	// The trail: requested, rejected, retried, acknowledged.
	rs, _, err := s.ListHandoffReceipts(ctx, id, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []domain.HandoffReceiptKind
	for _, r := range rs {
		kinds = append(kinds, r.Kind)
	}
	want := []domain.HandoffReceiptKind{domain.HandoffReceiptRequested, domain.HandoffReceiptRejected, domain.HandoffReceiptRetried, domain.HandoffReceiptAcknowledged}
	if len(kinds) != len(want) {
		t.Fatalf("trail %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("trail %v, want %v", kinds, want)
		}
	}
}

func TestHandoffReceiptsAreAppendOnlyAndTenantScoped(t *testing.T) {
	s, pool := setup(t)
	a := completedAction(t, s, "T1", "ONBOARDING", "onb-1")
	res, err := s.CreateHandoff(tctx("T1"), handoffReq(a), meta("hr"))
	if err != nil {
		t.Fatal(err)
	}
	// Row level security needs the tenant set, as in the service.
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(context.Background(), "SELECT set_config('app.tenant_id','T1',true)"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE workforce_handoff_receipts SET actor_id='x'`); err == nil {
		t.Fatal("a handoff receipt must not be updatable")
	}
	_ = tx.Rollback(context.Background())
	tx2, _ := pool.Begin(context.Background())
	defer tx2.Rollback(context.Background())
	_, _ = tx2.Exec(context.Background(), "SELECT set_config('app.tenant_id','T1',true)")
	if _, err := tx2.Exec(context.Background(), `DELETE FROM workforce_handoff_receipts`); err == nil {
		t.Fatal("a handoff receipt must not be deletable")
	}

	// Another tenant sees nothing, and cannot touch it.
	if _, err := s.GetHandoff(tctx("T2"), res.Handoff.HandoffID); !errors.Is(err, domain.ErrHandoffNotFound) {
		t.Fatalf("other tenant get: %v", err)
	}
	list, err := s.ListHandoffs(tctx("T2"), store.HandoffFilter{EntityID: "E1"})
	if err != nil || len(list) != 0 {
		t.Fatalf("other tenant list: %v %v", list, err)
	}
	if _, err := s.Acknowledge(tctx("T2"), res.Handoff.HandoffID, domain.AcknowledgeRequest{ExpectedVersion: 1, Outcome: domain.OutcomeAccepted}, meta("svc")); !errors.Is(err, domain.ErrHandoffNotFound) {
		t.Fatalf("other tenant ack: %v", err)
	}
	own, err := s.ListHandoffs(tctx("T1"), store.HandoffFilter{EntityID: "E1", State: domain.HandoffPending})
	if err != nil || len(own) != 1 {
		t.Fatalf("own list: %v %v", own, err)
	}
}
