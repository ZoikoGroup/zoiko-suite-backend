package store

import (
	"errors"
	"testing"
	"time"

	"zoiko.io/privacy-consent-svc/internal/domain"
)

func TestPropagation_PG_FlowLedgerAndIsolation(t *testing.T) {
	s, _ := newStore(t)
	ctx := tctx(tenantA)
	nvA := noticeIn(t, s, tenantA, domain.NoticeStatusPublished).NoticeVersionID
	rc := record(t, s, tenantA, creq("subj-prop", "marketing", nvA, "GRANTED"))
	id := rc.ConsentReceiptID

	if _, err := s.AddPropagationTarget(ctx, id, "crm", "p"); !errors.Is(err, domain.ErrNotWithdrawn) {
		t.Fatalf("target before withdrawal: %v", err)
	}
	if _, err := s.WithdrawConsent(ctx, id, "WEB", "p", "c"); err != nil {
		t.Fatal(err)
	}
	ledgerState := func() string {
		p, err := s.ListLedger(ctx, domain.LedgerFilter{Status: domain.ConsentStatusWithdrawn})
		if err != nil || len(p.Data) != 1 {
			t.Fatalf("ledger: %v %d", err, len(p.Data))
		}
		return p.Data[0].PropagationState
	}
	if st := ledgerState(); st != domain.PropagationUnconfirmed {
		t.Fatalf("no targets: ledger says %q", st)
	}

	for _, sys := range []string{"crm", "email"} {
		if _, err := s.AddPropagationTarget(ctx, id, sys, "p"); err != nil {
			t.Fatalf("add %s: %v", sys, err)
		}
	}
	if _, err := s.AddPropagationTarget(ctx, id, "crm", "p"); !errors.Is(err, domain.ErrPropagationTargetExists) {
		t.Fatalf("duplicate: %v", err)
	}
	if st := ledgerState(); st != domain.PropagationPending {
		t.Fatalf("declared, silent: %q", st)
	}

	// Another tenant can neither see nor report on this withdrawal.
	if _, err := s.GetPropagation(tctx(tenantB), id); !errors.Is(err, domain.ErrConsentReceiptNotFound) {
		t.Fatalf("cross-tenant read: %v", err)
	}
	if _, err := s.RecordPropagationConfirmation(tctx(tenantB), id, "crm", domain.PropagationConfirmationRequest{ConsentReceiptID: id, Outcome: "ACK"}, "x"); !errors.Is(err, domain.ErrConsentReceiptNotFound) {
		t.Fatalf("cross-tenant confirm: %v", err)
	}

	old := time.Now().UTC().Add(-48 * time.Hour)
	if _, err := s.RecordPropagationConfirmation(ctx, id, "crm", domain.PropagationConfirmationRequest{ConsentReceiptID: id, Outcome: "ACK", ObservedEffectAt: &old}, "x"); !errors.Is(err, domain.ErrConfirmationStale) {
		t.Fatalf("effect before the withdrawal: %v", err)
	}
	if _, err := s.RecordPropagationConfirmation(ctx, id, "crm", domain.PropagationConfirmationRequest{ConsentReceiptID: "other", Outcome: "ACK"}, "x"); !errors.Is(err, domain.ErrConfirmationStale) {
		t.Fatalf("other consent version: %v", err)
	}
	if _, err := s.RecordPropagationConfirmation(ctx, id, "email", domain.PropagationConfirmationRequest{ConsentReceiptID: id, Outcome: "FAILED", ErrorReason: "timeout"}, "x"); err != nil {
		t.Fatal(err)
	}
	if st := ledgerState(); st != domain.PropagationException {
		t.Fatalf("a failure: ledger says %q", st)
	}
	for _, sys := range []string{"crm", "email"} {
		if _, err := s.RecordPropagationConfirmation(ctx, id, sys, domain.PropagationConfirmationRequest{ConsentReceiptID: id, Outcome: "ACK"}, "x"); err != nil {
			t.Fatalf("ack %s: %v", sys, err)
		}
	}
	if st := ledgerState(); st != domain.PropagationConfirmed {
		t.Fatalf("all acknowledged: ledger says %q", st)
	}
	if _, err := s.RecordPropagationConfirmation(ctx, id, "crm", domain.PropagationConfirmationRequest{ConsentReceiptID: id, Outcome: "FAILED", ErrorReason: "late"}, "x"); !errors.Is(err, domain.ErrAlreadyAcknowledged) {
		t.Fatalf("downgrade: %v", err)
	}
	v, err := s.GetPropagation(ctx, id)
	if err != nil || v.State != domain.PropagationConfirmed || v.Total != 2 {
		t.Fatalf("view: %+v %v", v, err)
	}
	for _, tg := range v.Targets {
		if tg.TargetSystemID == "email" && tg.RetryCount != 1 {
			t.Errorf("email should have counted one failed attempt: %+v", tg)
		}
	}
	sum, _ := s.SummariseLedger(ctx, time.Now().UTC())
	if sum.WithdrawnByPropagation[domain.PropagationConfirmed] != 1 || sum.WithdrawnNoPropagationEvidence != 0 {
		t.Fatalf("summary: %+v", sum)
	}
}

func TestConsentHistory_PG_OrderedAndComplete(t *testing.T) {
	s, _ := newStore(t)
	ctx := tctx(tenantA)
	nv := noticeIn(t, s, tenantA, domain.NoticeStatusPublished).NoticeVersionID
	rc := record(t, s, tenantA, creq("subj-hist", "marketing", nv, "GRANTED"))
	id := rc.ConsentReceiptID
	if _, err := s.WithdrawConsent(ctx, id, "WEB", "p", "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddPropagationTarget(ctx, id, "crm", "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordPropagationConfirmation(ctx, id, "crm", domain.PropagationConfirmationRequest{ConsentReceiptID: id, Outcome: "FAILED", ErrorReason: "timeout"}, "sys"); err != nil {
		t.Fatal(err)
	}
	h, err := s.GetConsentHistory(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for i, e := range h.Events {
		types = append(types, e.EventType)
		if i > 0 && e.At.Before(h.Events[i-1].At) {
			t.Errorf("events out of order: %v", types)
		}
	}
	want := []string{"CONSENT_CAPTURED", "CONSENT_WITHDRAWN", "PROPAGATION_TARGET_DECLARED", "PROPAGATION_FAILED"}
	if len(types) != len(want) {
		t.Fatalf("events %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("events %v, want %v", types, want)
		}
	}
	if _, err := s.GetConsentHistory(tctx(tenantB), id); !errors.Is(err, domain.ErrConsentReceiptNotFound) {
		t.Fatalf("cross-tenant history: %v", err)
	}
}
