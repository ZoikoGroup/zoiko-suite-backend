package events_test

// TR-05c3: the inbound transfer credit consumer's dispatch and decoding, without a database or broker.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/events"
)

type fakeCreditWriter struct {
	credits   []domain.InboundTransferCredit
	reversals []domain.InboundTransferCreditReversal
	err       error
}

func (f *fakeCreditWriter) RecordInboundTransferCreditInTx(_ context.Context, _ pgx.Tx, c domain.InboundTransferCredit) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.credits = append(f.credits, c)
	return "inbound-credit-recorded", nil
}

func (f *fakeCreditWriter) RecordInboundTransferCreditReversalInTx(_ context.Context, _ pgx.Tx, r domain.InboundTransferCreditReversal) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.reversals = append(f.reversals, r)
	return "inbound-credit-reversal-recorded", nil
}

func creditEvent(t *testing.T, id, eventType string, mod func(map[string]any)) []byte {
	t.Helper()
	data := map[string]any{"settlement_id": "set-1", "tenant_id": "tenant-1", "legal_entity_id": "ent-b", "bank_account_id": "acct-b",
		"transaction_id": "txn-1", "direction": "CREDIT", "amount": json.RawMessage("1250.40"), "currency": "usd",
		"value_date": "2026-12-10", "booking_date": "2026-12-10", "bank_value_date": "2026-12-11", "classification": "TRANSFER",
		"customer_reference": "ref-9", "reversal_id": "rev-1", "reason": "credited in error"}
	if mod != nil {
		mod(data)
	}
	raw, _ := json.Marshal(data)
	env := map[string]any{"id": id, "type": eventType, "tenantid": "tenant-1", "data": json.RawMessage(raw)}
	if strings.HasPrefix(eventType, "banking.") {
		env = map[string]any{"event_id": id, "event_type": eventType, "tenant_id": "tenant-1", "data": json.RawMessage(raw)}
	}
	b, _ := json.Marshal(env)
	return b
}

const confirmedType = "com.zoikosuite.banking.inbound-settlement.confirmed"

func TestInboundCredit_ATransferCreditIsKeptExactly(t *testing.T) {
	w, p := &fakeCreditWriter{}, newFakeProcessor(3)
	c := events.NewInboundTransferCreditConsumer(zap.NewNop(), w, p)
	c.SetRetryDelay(0)
	if err := c.Handle(context.Background(), creditEvent(t, "e1", confirmedType, nil)); err != nil {
		t.Fatal(err)
	}
	if len(w.credits) != 1 {
		t.Fatalf("credits %+v", w.credits)
	}
	got := w.credits[0]
	if got.Amount != "1250.4" || got.CurrencyCode != "usd" || got.BookingDate != "2026-12-10" || got.BankValueDate == nil ||
		*got.BankValueDate != "2026-12-11" || got.SettlementID != "set-1" || got.SourceEventID != "e1" || got.TenantID != "tenant-1" {
		t.Fatalf("credit %+v", got)
	}
	// The legacy envelope too; an absent bank value date stays absent.
	if err := c.Handle(context.Background(), creditEvent(t, "e2", "banking.inbound-settlement.confirmed", func(d map[string]any) { delete(d, "bank_value_date") })); err != nil {
		t.Fatal(err)
	}
	if len(w.credits) != 2 || w.credits[1].BankValueDate != nil {
		t.Fatalf("legacy %+v", w.credits)
	}
}

func TestInboundCredit_OtherCreditsAndEventsAreNotTreasurys(t *testing.T) {
	w, p := &fakeCreditWriter{}, newFakeProcessor(3)
	c := events.NewInboundTransferCreditConsumer(zap.NewNop(), w, p)
	for i, raw := range [][]byte{
		creditEvent(t, "n1", confirmedType, func(d map[string]any) { d["classification"] = "CUSTOMER_RECEIPT" }),
		creditEvent(t, "n2", "com.zoikosuite.banking.inbound-settlement.reversed", func(d map[string]any) { d["classification"] = "REFUND" }),
		creditEvent(t, "n3", "com.zoikosuite.banking.bank-statement.accepted", nil),
		[]byte("{"),
	} {
		if err := c.Handle(context.Background(), raw); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if len(w.credits)+len(w.reversals) != 0 || len(p.attempts) != 0 {
		t.Fatalf("recorded %+v %+v, inbox %v", w.credits, w.reversals, p.attempts)
	}
}

func TestInboundCredit_AReversalIsKept(t *testing.T) {
	w, p := &fakeCreditWriter{}, newFakeProcessor(3)
	c := events.NewInboundTransferCreditConsumer(zap.NewNop(), w, p)
	if err := c.Handle(context.Background(), creditEvent(t, "r1", "com.zoikosuite.banking.inbound-settlement.reversed", nil)); err != nil {
		t.Fatal(err)
	}
	if len(w.reversals) != 1 || w.reversals[0].SettlementID != "set-1" || w.reversals[0].ReversalID != "rev-1" || w.reversals[0].SourceEventID != "r1" {
		t.Fatalf("reversals %+v", w.reversals)
	}
	if err := c.Handle(context.Background(), creditEvent(t, "r2", "com.zoikosuite.banking.inbound-settlement.reversed", func(d map[string]any) { d["reversal_id"] = "" })); err != nil {
		t.Fatal(err)
	}
	if p.state["r2"] != inbox.StateQuarantine {
		t.Fatalf("a reversal without its id: %s", p.state["r2"])
	}
	// Banking's legacy event type is a reversal too, never taken for a credit.
	if err := c.Handle(context.Background(), creditEvent(t, "r3", "banking.inbound-settlement.reversed", func(d map[string]any) { d["settlement_id"] = "set-3" })); err != nil {
		t.Fatal(err)
	}
	if len(w.reversals) != 2 || w.reversals[1].SettlementID != "set-3" || len(w.credits) != 0 {
		t.Fatalf("legacy reversal: reversals %+v credits %+v", w.reversals, w.credits)
	}
}

func TestInboundCredit_MalformedIsQuarantined(t *testing.T) {
	for _, c := range []struct {
		name string
		mod  func(map[string]any)
	}{
		{"another tenant", func(d map[string]any) { d["tenant_id"] = "tenant-2" }},
		{"no settlement", func(d map[string]any) { d["settlement_id"] = " " }},
		{"no account", func(d map[string]any) { delete(d, "bank_account_id") }},
		{"no entity", func(d map[string]any) { d["legal_entity_id"] = "" }},
		{"a debit", func(d map[string]any) { d["direction"] = "DEBIT" }},
		{"zero", func(d map[string]any) { d["amount"] = json.RawMessage("0") }},
		{"no amount", func(d map[string]any) { delete(d, "amount") }},
		{"null amount", func(d map[string]any) { d["amount"] = nil }},
		{"a fraction", func(d map[string]any) { d["amount"] = "1/3" }},
		{"a currency of four letters", func(d map[string]any) { d["currency"] = "USDT" }},
		{"no booking date", func(d map[string]any) { delete(d, "booking_date") }},
		{"a value date that is no day", func(d map[string]any) { d["bank_value_date"] = "2026-13-01" }},
		{"amount as text that is no number", func(d map[string]any) { d["amount"] = "12,50" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, p := &fakeCreditWriter{}, newFakeProcessor(3)
			con := events.NewInboundTransferCreditConsumer(zap.NewNop(), w, p)
			if err := con.Handle(context.Background(), creditEvent(t, "m", confirmedType, c.mod)); err != nil {
				t.Fatal(err)
			}
			if p.state["m"] != inbox.StateQuarantine || len(w.credits) != 0 {
				t.Fatalf("state %s credits %+v", p.state["m"], w.credits)
			}
		})
	}
	// An amount Banking sends as text is read exactly.
	w, p := &fakeCreditWriter{}, newFakeProcessor(3)
	con := events.NewInboundTransferCreditConsumer(zap.NewNop(), w, p)
	if err := con.Handle(context.Background(), creditEvent(t, "s", confirmedType, func(d map[string]any) { d["amount"] = "0.10" })); err != nil {
		t.Fatal(err)
	}
	if len(w.credits) != 1 || w.credits[0].Amount != "0.1" {
		t.Fatalf("text amount %+v", w.credits)
	}
}

// The store's refusal of contradictory evidence is quarantined; an outage is retried.
func TestInboundCredit_StoreErrors(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{domain.ErrInboundCreditMismatch, inbox.StateQuarantine},
		{domain.ErrLegEvidenceConflict, inbox.StateQuarantine},
	} {
		w, p := &fakeCreditWriter{err: c.err}, newFakeProcessor(3)
		con := events.NewInboundTransferCreditConsumer(zap.NewNop(), w, p)
		if err := con.Handle(context.Background(), creditEvent(t, "x", confirmedType, nil)); err != nil {
			t.Fatal(err)
		}
		if p.state["x"] != c.want || p.attempts["x"] != 1 {
			t.Fatalf("%v: state %s attempts %d", c.err, p.state["x"], p.attempts["x"])
		}
	}
	w, p := &fakeCreditWriter{err: errors.New("connection reset")}, newFakeProcessor(3)
	con := events.NewInboundTransferCreditConsumer(zap.NewNop(), w, p)
	con.SetRetryDelay(0)
	_ = con.Handle(context.Background(), creditEvent(t, "y", confirmedType, nil))
	if p.attempts["y"] != 3 || p.state["y"] != inbox.StateQuarantine {
		t.Fatalf("outage: attempts %d state %s", p.attempts["y"], p.state["y"])
	}
}
