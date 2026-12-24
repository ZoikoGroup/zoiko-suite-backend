//go:build integration

package store_test

// Tracker TR-05c3 (CTO directives ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18; migration 000037): each leg of a transfer
// carries its own bank evidence and dates; the journal waits for both legs on the same bank value date; legs on
// different dates are an accounting exception that blocks the close of both entities.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/events"
	"zoiko.io/treasury-svc/internal/store"
)

type c3 struct {
	*tr05
	srcEntity, tgtEntity string
	credits              *events.InboundTransferCreditConsumer
}

// newC3 is a tenant with a paying account (entity A) and a receiving account (entity B).
func newC3(t *testing.T) *c3 {
	t.Helper()
	x := newTR05(t)
	acct := newTestAccount(x.tenantID, uuid.NewString())
	if _, err := createBankAccount(t, testStore, x.ctx, acct); err != nil {
		t.Fatal(err)
	}
	x.tgt = acct.BankAccountID
	ib, err := inbox.New(testStore, events.InboundTransferCreditConsumerName, inbox.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ib.SetRegion("uk")
	c := events.NewInboundTransferCreditConsumer(zap.NewNop(), testStore, ib)
	c.SetRetryDelay(0)
	return &c3{tr05: x, srcEntity: x.legalEntityID, tgtEntity: acct.LegalEntityID, credits: c}
}

func ds(s string) *string { return &s }

// settle delivers BNK-07's state for the transfer's payment; line "" sends no statement evidence (a provider-settled
// payment). eventType is settled or settlement-evidenced.
func (x *c3) settle(eventID, eventType, transferID, line, booking string, value *string) {
	x.t.Helper()
	x.settlePayment(eventID, eventType, transferID, "pay-"+transferID, line, booking, value)
}

// settlePayment is settle for a named payment of the transfer.
func (x *c3) settlePayment(eventID, eventType, transferID, paymentID, line, booking string, value *string) {
	x.t.Helper()
	state := map[string]any{"PaymentID": paymentID, "TenantID": x.tenantID, "LegalEntityID": "ent",
		"SourceReference": "treasury-transfer:" + transferID, "Status": "SETTLED", "FinalitySource": "STATEMENT",
		"HasOpenConflict": false, "UpdatedAt": "2026-12-17T10:00:00Z"}
	if line != "" {
		state["SettlementBookingDate"] = booking
		state["SettlementEvidenceReference"] = "bank-statement-line:" + line
		if value != nil {
			state["SettlementValueDate"] = *value
		}
	}
	data, _ := json.Marshal(state)
	ev, _ := json.Marshal(map[string]any{"id": eventID, "type": "com.zoikosuite.banking.payment-execution-state." + eventType,
		"tenantid": x.tenantID, "residencyregion": "uk", "classification": "confidential", "data": json.RawMessage(data)})
	if err := x.c.Handle(context.Background(), ev); err != nil {
		x.t.Fatal(err)
	}
}

type creditEv struct {
	settlementID, account, entity, amount, currency, booking, classification, direction, tenant string
	value                                                                                       *string
}

// credit delivers Banking's inbound-settlement.confirmed for a TRANSFER credit of 100.00 USD into the receiving
// account booked 2026-12-10, changed by mod.
func (x *c3) credit(eventID string, mod func(*creditEv)) creditEv {
	x.t.Helper()
	c := creditEv{settlementID: "set-" + uuid.NewString(), account: x.tgt, entity: x.tgtEntity, amount: "100.00", currency: "USD",
		booking: "2026-12-10", classification: "TRANSFER", direction: "CREDIT", tenant: x.tenantID, value: ds("2026-12-10")}
	if mod != nil {
		mod(&c)
	}
	payload := map[string]any{"settlement_id": c.settlementID, "settlement_key": "TXN:t", "tenant_id": c.tenant, "legal_entity_id": c.entity,
		"bank_account_id": c.account, "transaction_id": "txn-" + c.settlementID, "transaction_version": 1, "direction": c.direction,
		"amount": json.RawMessage(c.amount), "currency": c.currency, "value_date": c.booking, "booking_date": c.booking,
		"confirmed_at": "2026-12-10T12:00:00Z", "provider_alias": "bank", "classification": c.classification, "identified": false,
		"customer_reference": ""}
	if c.value != nil {
		payload["bank_value_date"] = *c.value
	}
	data, _ := json.Marshal(payload)
	ev, _ := json.Marshal(map[string]any{"id": eventID, "type": "com.zoikosuite.banking.inbound-settlement.confirmed",
		"tenantid": x.tenantID, "residencyregion": "uk", "classification": "confidential", "data": json.RawMessage(data)})
	if err := x.credits.Handle(context.Background(), ev); err != nil {
		x.t.Fatal(err)
	}
	return c
}

func (x *c3) reverse(eventID, settlementID, classification string) {
	x.t.Helper()
	data, _ := json.Marshal(map[string]any{"reversal_id": "rev-" + settlementID, "settlement_id": settlementID, "tenant_id": x.tenantID,
		"legal_entity_id": x.tgtEntity, "transaction_id": "txn", "amount": json.RawMessage("100.00"), "currency": "USD",
		"classification": classification, "reason": "credited in error", "evidence_reference": "bank-letter-1", "reversed_at": "2026-12-11T09:00:00Z"})
	ev, _ := json.Marshal(map[string]any{"id": eventID, "type": "com.zoikosuite.banking.inbound-settlement.reversed",
		"tenantid": x.tenantID, "residencyregion": "uk", "classification": "confidential", "data": json.RawMessage(data)})
	if err := x.credits.Handle(context.Background(), ev); err != nil {
		x.t.Fatal(err)
	}
}

func (x *c3) link(transferID, settlementID, by string) (*domain.TransferLegs, bool, error) {
	return testStore.LinkTransferCreditEvidence(x.ctx, domain.LinkCreditEvidenceParams{TenantID: x.tenantID, TransferID: transferID,
		SettlementID: settlementID, ActorPrincipalID: by})
}

func (x *c3) legs(transferID string) *domain.TransferLegs {
	x.t.Helper()
	l, err := testStore.TransferLegs(x.ctx, x.tenantID, transferID)
	if err != nil {
		x.t.Fatal(err)
	}
	return l
}

func (x *c3) blockers(entity, through string) []domain.TreasuryCloseBlocker {
	x.t.Helper()
	d, _ := time.Parse(time.DateOnly, through)
	b, err := testStore.ListTreasuryCloseBlockers(x.ctx, x.tenantID, entity, d)
	if err != nil {
		x.t.Fatal(err)
	}
	return b
}

func (x *c3) valueDate(tr *domain.TreasuryTransfer) (string, bool, error) {
	d, ok, err := testStore.BankValueDate(x.ctx, x.get(tr.TransferID))
	if !ok {
		return "", ok, err
	}
	return d.Format(time.DateOnly), ok, err
}

// inboxResult is what a consumer recorded for a delivery.
func (x *c3) inboxResult(eventID string) string {
	x.t.Helper()
	var ref string
	_ = testStore.InTx(context.Background(), x.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT COALESCE(result_ref, '') FROM eventing_inbox WHERE tenant_id = $1 AND event_id = $2`,
			x.tenantID, eventID).Scan(&ref)
	})
	return ref
}

// inboxAttempts is how many times a consumer tried a delivery.
func (x *c3) inboxAttempts(eventID string) int {
	x.t.Helper()
	var n int
	_ = testStore.InTx(context.Background(), x.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT attempt_count FROM eventing_inbox WHERE tenant_id = $1 AND event_id = $2`,
			x.tenantID, eventID).Scan(&n)
	})
	return n
}

func str(p *string) string {
	if p == nil {
		return "<none>"
	}
	return *p
}

func TestTR05c3_TheDebitLegIsTheStatementProvenSettlement(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	ev := uuid.NewString()
	x.settle(ev, "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-09"))
	l := x.legs(tr.TransferID)
	if l.Debit == nil || l.Debit.BookingDate != "2026-12-10" || str(l.Debit.ValueDate) != "2026-12-09" ||
		l.Debit.EvidenceReference != "bank-statement-line:line-1" || l.Debit.PaymentID != "pay-"+tr.TransferID ||
		l.Debit.BankAccountID != x.src || l.Debit.LegalEntityID != x.srcEntity || l.Debit.SourceEventID != ev {
		t.Fatalf("debit leg %+v", l.Debit)
	}
	if l.Credit != nil || l.ValueDate != nil || l.Exception != nil {
		t.Fatalf("legs %+v: no credit yet, so no posting date", l)
	}
	if _, ok, err := x.valueDate(tr); ok || err != nil {
		t.Fatalf("journal must be held without the credit leg: %v %v", ok, err)
	}
	// Redelivery, and the same evidence on another event: nothing new, and applied (not quarantined).
	x.settle(ev, "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-09"))
	same := uuid.NewString()
	x.settle(same, "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-09"))
	if got := x.inboxState(x.tenantID, same); got != string(inbox.StateCompleted) {
		t.Fatalf("the same evidence again: inbox %s", got)
	}
	// A report about a payment that did not settle the transfer evidences nothing.
	another := uuid.NewString()
	x.settlePayment(another, "settled", tr.TransferID, "pay-other", "line-7", "2026-12-10", ds("2026-12-09"))
	if got := x.inboxState(x.tenantID, another); got != string(inbox.StateCompleted) {
		t.Fatalf("another payment's report: inbox %s", got)
	}
	// Other evidence for the same leg contradicts it: quarantined, never overwritten. Each fact on its own: the line,
	// the booking date, the value date (and an unknown one).
	for _, c := range []struct {
		line, booking string
		value         *string
	}{
		{"line-2", "2026-12-10", ds("2026-12-09")},
		{"line-1", "2026-12-11", ds("2026-12-09")},
		{"line-1", "2026-12-10", ds("2026-12-08")},
		{"line-1", "2026-12-10", nil},
	} {
		other := uuid.NewString()
		x.settle(other, "settled", tr.TransferID, c.line, c.booking, c.value)
		if got := x.inboxState(x.tenantID, other); got != string(inbox.StateQuarantine) {
			t.Fatalf("contradicting evidence %+v: inbox %s", c, got)
		}
		// Quarantined at once: retrying cannot change the evidence.
		if n := x.inboxAttempts(other); n != 1 {
			t.Fatalf("contradicting evidence %+v: %d attempts", c, n)
		}
	}
	if got := x.legs(tr.TransferID).Debit; got.EvidenceReference != "bank-statement-line:line-1" || str(got.ValueDate) != "2026-12-09" {
		t.Fatalf("debit leg changed: %+v", got)
	}
}

// A provider-settled payment has no statement dates: no debit leg until a statement line confirms it (TR-05c2's
// settlement-evidenced event), and then exactly that line's.
func TestTR05c3_ALaterConfirmationEvidencesTheDebit(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr.TransferID, "", "", nil)
	if got := x.get(tr.TransferID); got.SettledAt == nil {
		t.Fatal("the settlement itself is recorded as before")
	}
	if l := x.legs(tr.TransferID); l.Debit != nil {
		t.Fatalf("no statement evidence, no debit leg: %+v", l.Debit)
	}
	if b := x.blockers(x.srcEntity, "2026-12-31"); len(b) != 1 || b[0].Kind != domain.CloseBlockerJournalHeld ||
		b[0].Reason != "the debit leg has no statement evidence" || b[0].AffectsFrom != "2026-12-17" {
		t.Fatalf("blockers %+v", b)
	}
	x.settle(uuid.NewString(), "settlement-evidenced", tr.TransferID, "line-9", "2026-12-17", nil)
	l := x.legs(tr.TransferID)
	if l.Debit == nil || l.Debit.EvidenceReference != "bank-statement-line:line-9" || l.Debit.ValueDate != nil {
		t.Fatalf("debit %+v: the bank gave no value date, so none", l.Debit)
	}
	if b := x.blockers(x.srcEntity, "2026-12-31"); len(b) != 1 || b[0].Reason != "the bank gave no value date for the debit" || b[0].AffectsFrom != "2026-12-17" {
		t.Fatalf("blockers %+v", b)
	}
	// A report about another payment generation's payment, or another payment, records nothing.
	if l := x.legs(tr.TransferID); l.Debit.PaymentID != "pay-"+tr.TransferID {
		t.Fatal("debit leg is the settling payment's")
	}
}

func TestTR05c3_APersonLinksTheConfirmedCredit(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-10"))
	c := x.credit(uuid.NewString(), nil)

	if _, _, err := x.link(tr.TransferID, c.settlementID, "maker-1"); !errors.Is(err, domain.ErrCreditLinkerNotIndependent) {
		t.Fatalf("maker links: %v", err)
	}
	l, replay, err := x.link(tr.TransferID, c.settlementID, "treasury-ops-1")
	if err != nil || replay {
		t.Fatalf("link: %v %v", replay, err)
	}
	if l.Credit == nil || l.Credit.SettlementID != c.settlementID || l.Credit.EvidenceReference != domain.CreditEvidencePrefix+c.settlementID ||
		l.Credit.BankAccountID != x.tgt || l.Credit.LegalEntityID != x.tgtEntity || l.Credit.BookingDate != "2026-12-10" ||
		str(l.Credit.ValueDate) != "2026-12-10" || l.Credit.RecordedBy != "treasury-ops-1" {
		t.Fatalf("credit leg %+v", l.Credit)
	}
	if str(l.ValueDate) != "2026-12-10" || l.Exception != nil {
		t.Fatalf("legs on the same date: posting date %s, exception %+v", str(l.ValueDate), l.Exception)
	}
	if d, ok, err := x.valueDate(tr); !ok || err != nil || d != "2026-12-10" {
		t.Fatalf("journal date %s %v %v", d, ok, err)
	}
	if _, replay, err := x.link(tr.TransferID, c.settlementID, "treasury-ops-2"); err != nil || !replay {
		t.Fatalf("relink: %v %v", replay, err)
	}
	other := x.credit(uuid.NewString(), nil)
	if _, _, err := x.link(tr.TransferID, other.settlementID, "treasury-ops-1"); !errors.Is(err, domain.ErrLegEvidenceConflict) {
		t.Fatalf("a second live credit: %v", err)
	}
	// The credit evidences one transfer only.
	tr2 := x.submitted(true)
	if _, _, err := x.link(tr2.TransferID, c.settlementID, "treasury-ops-1"); !errors.Is(err, domain.ErrInboundCreditLinked) {
		t.Fatalf("credit reused: %v", err)
	}
	// Still held while the journal is unposted: both legs agree, it waits to be posted.
	if b := x.blockers(x.tgtEntity, "2026-12-10"); len(b) != 1 || b[0].Reason != "both legs are evidenced on the same bank value date; the journal is not posted yet" {
		t.Fatalf("receiving entity's blockers %+v", b)
	}
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "journal-1", "executor-1"); err != nil {
		t.Fatal(err)
	}
	for _, b := range x.blockers(x.srcEntity, "2026-12-31") {
		if b.TransferID == tr.TransferID {
			t.Fatalf("a posted transfer whose legs agree blocks nothing: %+v", b)
		}
	}
}

func TestTR05c3_TheCreditMustBeExactlyTheTransfers(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	for _, c := range []struct {
		name string
		mod  func(*creditEv)
		want error
	}{
		{"a cent more", func(c *creditEv) { c.amount = "100.01" }, domain.ErrInboundCreditMismatch},
		{"another currency", func(c *creditEv) { c.currency = "EUR" }, domain.ErrInboundCreditMismatch},
		{"into the paying account", func(c *creditEv) { c.account, c.entity = x.src, x.srcEntity }, domain.ErrInboundCreditMismatch},
		{"not a transfer", func(c *creditEv) { c.classification = "CUSTOMER_RECEIPT" }, domain.ErrInboundCreditNotFound},
		{"into an account treasury does not hold", func(c *creditEv) { c.account = uuid.NewString() }, domain.ErrInboundCreditNotFound},
	} {
		t.Run(c.name, func(t *testing.T) {
			ev := x.credit(uuid.NewString(), c.mod)
			if _, _, err := x.link(tr.TransferID, ev.settlementID, "treasury-ops-1"); !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
	// A credit into an account treasury does not hold is not kept, and says so.
	foreign := uuid.NewString()
	x.credit(foreign, func(c *creditEv) { c.account = uuid.NewString() })
	if got := x.inboxResult(foreign); got != store.InboundCreditNotTreasurys {
		t.Fatalf("foreign account: %q", got)
	}
	// Exact, not rounded: 100.0000 is the transfer's 100.
	ok := x.credit(uuid.NewString(), func(c *creditEv) { c.amount = "100.0000" })
	if _, _, err := x.link(tr.TransferID, ok.settlementID, "treasury-ops-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.link(tr.TransferID, "set-unknown", "treasury-ops-1"); !errors.Is(err, domain.ErrLegEvidenceConflict) {
		t.Fatalf("a live credit is linked: %v", err)
	}
	draft, err := x.create("100", true)
	if err != nil {
		t.Fatal(err)
	}
	c := x.credit(uuid.NewString(), nil)
	if _, _, err := x.link(draft.TransferID, c.settlementID, "treasury-ops-1"); !errors.Is(err, domain.ErrCreditLegNotSent) {
		t.Fatalf("a draft: %v", err)
	}
	if _, _, err := x.link(uuid.NewString(), c.settlementID, "treasury-ops-1"); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("no such transfer: %v", err)
	}
}

func TestTR05c3_LegsOnDifferentDatesAreAnAccountingException(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-09"))
	c := x.credit(uuid.NewString(), func(c *creditEv) { c.value = ds("2026-12-11") })
	l, _, err := x.link(tr.TransferID, c.settlementID, "treasury-ops-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.ValueDate != nil || l.Exception == nil || l.Exception.Kind != domain.CloseBlockerLegDatesDiffer ||
		l.Exception.DebitValueDate != "2026-12-09" || l.Exception.CreditValueDate != "2026-12-11" {
		t.Fatalf("legs %+v exception %+v", l, l.Exception)
	}
	if _, _, err := x.valueDate(tr); !errors.Is(err, domain.ErrLegValueDatesDiffer) {
		t.Fatalf("journal: %v", err)
	}
	for _, entity := range []string{x.srcEntity, x.tgtEntity} {
		b := x.blockers(entity, "2026-12-09")
		if len(b) != 1 || b[0].Kind != domain.CloseBlockerLegDatesDiffer || b[0].AffectsFrom != "2026-12-09" ||
			str(b[0].DebitValueDate) != "2026-12-09" || str(b[0].CreditValueDate) != "2026-12-11" || b[0].Amount != "100.0000" {
			t.Fatalf("entity %s blockers %+v", entity, b)
		}
		if b := x.blockers(entity, "2026-12-08"); len(b) != 0 {
			t.Fatalf("a close through the day before is not affected: %+v", b)
		}
	}
	if b := x.blockers(uuid.NewString(), "2026-12-31"); len(b) != 0 {
		t.Fatalf("another entity: %+v", b)
	}
}

func TestTR05c3_AReversedCreditEvidencesNothing(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-10"))
	c := x.credit(uuid.NewString(), nil)
	if _, _, err := x.link(tr.TransferID, c.settlementID, "treasury-ops-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "journal-1", "executor-1"); err != nil {
		t.Fatal(err)
	}
	rev := uuid.NewString()
	x.reverse(rev, c.settlementID, "TRANSFER")
	x.reverse(rev, c.settlementID, "TRANSFER")
	l := x.legs(tr.TransferID)
	if l.Credit != nil || len(l.ReversedCredits) != 1 || !l.ReversedCredits[0].Reversed || l.ValueDate != nil {
		t.Fatalf("legs after the reversal %+v", l)
	}
	if b := x.blockers(x.tgtEntity, "2026-12-31"); len(b) != 1 || b[0].Kind != domain.CloseBlockerCreditReversed || b[0].AffectsFrom != "2026-12-10" {
		t.Fatalf("a journal posted on a reversed credit: %+v", b)
	}
	if _, _, err := x.link(tr.TransferID, c.settlementID, "treasury-ops-1"); !errors.Is(err, domain.ErrInboundCreditReversed) {
		t.Fatalf("relinking the reversed credit: %v", err)
	}
	// The real credit, linked in its place, evidences the leg again.
	c2 := x.credit(uuid.NewString(), nil)
	if l, _, err := x.link(tr.TransferID, c2.settlementID, "treasury-ops-1"); err != nil || l.Credit == nil || l.Credit.SettlementID != c2.settlementID || len(l.ReversedCredits) != 1 {
		t.Fatalf("new credit: %+v %v", l, err)
	}
	if b := x.blockers(x.tgtEntity, "2026-12-31"); len(b) != 0 {
		t.Fatalf("blockers %+v", b)
	}
	// A reversal that arrives before its credit still stops the credit being evidence.
	early := "set-" + uuid.NewString()
	x.reverse(uuid.NewString(), early, "TRANSFER")
	x.credit(uuid.NewString(), func(c *creditEv) { c.settlementID = early })
	tr2 := x.submitted(true)
	if _, _, err := x.link(tr2.TransferID, early, "treasury-ops-1"); !errors.Is(err, domain.ErrInboundCreditReversed) {
		t.Fatalf("credit reversed before it arrived: %v", err)
	}
	// Reversals of other classifications are not treasury's.
	x.reverse(uuid.NewString(), c2.settlementID, "CUSTOMER_RECEIPT")
	if l := x.legs(tr.TransferID); l.Credit == nil {
		t.Fatal("a non-transfer reversal changed nothing")
	}
	// A posted journal whose credit was replaced by one on another value date: the live legs now disagree.
	tr3 := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr3.TransferID, "line-3", "2026-12-10", ds("2026-12-10"))
	first := x.credit(uuid.NewString(), nil)
	if _, _, err := x.link(tr3.TransferID, first.settlementID, "treasury-ops-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr3.TransferID, "journal-3", "executor-1"); err != nil {
		t.Fatal(err)
	}
	x.reverse(uuid.NewString(), first.settlementID, "TRANSFER")
	late := x.credit(uuid.NewString(), func(c *creditEv) { c.value = ds("2026-12-12") })
	if _, _, err := x.link(tr3.TransferID, late.settlementID, "treasury-ops-1"); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, b := range x.blockers(x.tgtEntity, "2026-12-31") {
		if b.TransferID == tr3.TransferID {
			found = b.Kind == domain.CloseBlockerLegDatesDiffer && b.AffectsFrom == "2026-12-10"
		}
	}
	if !found {
		t.Fatalf("posted transfer with disagreeing legs: %+v", x.blockers(x.tgtEntity, "2026-12-31"))
	}
}

// A reversal being recorded holds the credit: a link deciding on it waits, then sees the reversal and refuses.
func TestTR05c3_AReversalInFlightStopsALink(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	c := x.credit(uuid.NewString(), nil)
	bg := context.Background()
	tx, err := testPool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(bg) //nolint:errcheck // committed below
	if _, err := testStore.RecordInboundTransferCreditReversalInTx(bg, tx, domain.InboundTransferCreditReversal{TenantID: x.tenantID,
		SettlementID: c.settlementID, ReversalID: "rev-1", Reason: "credited in error", SourceEventID: uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := x.link(tr.TransferID, c.settlementID, "treasury-ops-1")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the link did not wait for the reversal in flight: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(bg); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, domain.ErrInboundCreditReversed) {
		t.Fatalf("link after the reversal committed: %v", err)
	}
}

// Banking's contract: anything malformed is quarantined with its evidence; a redelivery under the same settlement id
// with other facts contradicts it.
func TestTR05c3_TheCreditConsumerRefusesWhatBreaksTheContract(t *testing.T) {
	x := newC3(t)
	for _, c := range []struct {
		name string
		mod  func(*creditEv)
	}{
		{"a debit", func(c *creditEv) { c.direction = "DEBIT" }},
		{"another tenant's payload", func(c *creditEv) { c.tenant = uuid.NewString() }},
		{"a negative amount", func(c *creditEv) { c.amount = "-100.00" }},
		{"an amount that is not a number", func(c *creditEv) { c.amount = `"12,50"` }},
		{"a timestamp for a booking date", func(c *creditEv) { c.booking = "2026-12-10T00:00:00Z" }},
		{"no such value date", func(c *creditEv) { c.value = ds("2026-02-30") }},
		{"the account's other entity", func(c *creditEv) { c.entity = uuid.NewString() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			ev := uuid.NewString()
			x.credit(ev, c.mod)
			if got := x.inboxState(x.tenantID, ev); got != string(inbox.StateQuarantine) {
				t.Fatalf("inbox %s", got)
			}
		})
	}
	first := x.credit(uuid.NewString(), nil)
	dup := uuid.NewString()
	x.credit(dup, func(c *creditEv) { c.settlementID = first.settlementID })
	if got := x.inboxState(x.tenantID, dup); got != string(inbox.StateCompleted) {
		t.Fatalf("same facts again: %s", got)
	}
	changed := uuid.NewString()
	x.credit(changed, func(c *creditEv) { c.settlementID, c.value = first.settlementID, ds("2026-12-12") })
	if got := x.inboxState(x.tenantID, changed); got != string(inbox.StateQuarantine) {
		t.Fatalf("other facts under the same settlement: %s", got)
	}
}

func TestTR05c3_LegsAreTenantScoped(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-10"))
	c := x.credit(uuid.NewString(), nil)
	other := uuid.NewString()
	l, err := testStore.TransferLegs(x.ctx, other, tr.TransferID)
	if err != nil || l.Debit != nil {
		t.Fatalf("another tenant sees %+v %v", l, err)
	}
	if _, _, err := testStore.LinkTransferCreditEvidence(x.ctx, domain.LinkCreditEvidenceParams{TenantID: other, TransferID: tr.TransferID,
		SettlementID: c.settlementID, ActorPrincipalID: "ops"}); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("another tenant links: %v", err)
	}
	b, err := testStore.ListTreasuryCloseBlockers(x.ctx, other, x.srcEntity, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC))
	if err != nil || len(b) != 0 {
		t.Fatalf("another tenant's blockers %+v %v", b, err)
	}
	x.reverse(uuid.NewString(), c.settlementID, "TRANSFER")
	// As the application role (no superuser, no RLS bypass): another tenant reads none of the rows; its own reads them.
	bg := context.Background()
	for _, stmt := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr04_app') THEN
			CREATE ROLE tr04_app LOGIN PASSWORD 'tr04' NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`GRANT USAGE ON SCHEMA public TO tr04_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tr04_app`,
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr05c3_owner') THEN
			CREATE ROLE tr05c3_owner NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
	} {
		if _, err := testPool.Exec(bg, stmt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testPool.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = "tr04_app", "tr04"
	appPool, err := pgxpool.NewWithConfig(bg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer appPool.Close()
	app := store.New(appPool, zap.NewNop(), store.WithEventRegion("uk"))
	tables := []string{"treasury_transfer_leg_evidence", "treasury_inbound_transfer_credits", "treasury_inbound_transfer_credit_reversals"}
	counts := func(tx pgx.Tx) []int {
		out := []int{}
		for _, table := range tables {
			var n int
			if err := tx.QueryRow(bg, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return out
	}
	for _, c := range []struct {
		tenant string
		want   int
	}{{other, 0}, {x.tenantID, 1}} {
		if err := app.InTx(bg, c.tenant, func(tx pgx.Tx) error {
			for i, n := range counts(tx) {
				if n != c.want {
					t.Errorf("application role, tenant %s: %s has %d rows, want %d", c.tenant, tables[i], n, c.want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Row security is forced: the tables' owner, when it is the application's role, is held to its tenant too.
	tx, err := testPool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(bg) //nolint:errcheck // never committed
	for _, table := range tables {
		if _, err := tx.Exec(bg, `ALTER TABLE `+table+` OWNER TO tr05c3_owner`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(bg, `SET LOCAL ROLE tr05c3_owner`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(bg, `SELECT set_config('app.tenant_id', $1, true)`, other); err != nil {
		t.Fatal(err)
	}
	for i, n := range counts(tx) {
		if n != 0 {
			t.Errorf("the owner reads %d rows of %s for another tenant", n, tables[i])
		}
	}
}

// The database holds the rules for any writer.
func TestTR05c3_TheDatabaseHoldsTheRules(t *testing.T) {
	x := newC3(t)
	tr := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-10"))
	c := x.credit(uuid.NewString(), nil)
	wrong := x.credit(uuid.NewString(), func(c *creditEv) { c.amount = "99.99" })
	laterValue := x.credit(uuid.NewString(), func(c *creditEv) { c.value = ds("2026-12-11") })
	reversed := x.credit(uuid.NewString(), nil)
	x.reverse(uuid.NewString(), reversed.settlementID, "TRANSFER")
	bg := context.Background()
	exec := func(q string, args ...any) error {
		tx, err := testPool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(bg) //nolint:errcheck // never committed
		_, err = tx.Exec(bg, q, args...)
		return err
	}
	insertCredit := `INSERT INTO treasury_transfer_leg_evidence (tenant_id, transfer_id, leg, legal_entity_id, bank_account_id, booking_date,
		value_date, evidence_reference, settlement_id, source_event_id, recorded_by)
		VALUES ($1, $2, 'CREDIT', $3, $4, '2026-12-10', '2026-12-10', 'banking-inbound-settlement:' || $5, $5, 'ev', 'ops')`
	for _, k := range []struct {
		name, sql, want string
		args            []any
	}{
		{"leg changed", `UPDATE treasury_transfer_leg_evidence SET value_date = '2026-12-01'`, "written once", nil},
		{"leg removed", `DELETE FROM treasury_transfer_leg_evidence`, "written once", nil},
		{"credit changed", `UPDATE treasury_inbound_transfer_credits SET amount = 1`, "written once", nil},
		{"reversal changed", `UPDATE treasury_inbound_transfer_credit_reversals SET reason = 'none'`, "written once", nil},
		{"reversal removed", `DELETE FROM treasury_inbound_transfer_credit_reversals`, "written once", nil},
		{"a credit on another value date than the bank's", insertCredit, "exactly the transfer's amount", []any{x.tenantID, tr.TransferID, x.tgtEntity, x.tgt, laterValue.settlementID}},
		{"a credit naming the paying entity", insertCredit, "exactly the transfer's amount", []any{x.tenantID, tr.TransferID, x.srcEntity, x.tgt, c.settlementID}},
		{"a reversed credit", insertCredit, "evidences nothing", []any{x.tenantID, tr.TransferID, x.tgtEntity, x.tgt, reversed.settlementID}},
		{"a credit under another reference", `INSERT INTO treasury_transfer_leg_evidence (tenant_id, transfer_id, leg, legal_entity_id, bank_account_id,
			booking_date, value_date, evidence_reference, settlement_id, source_event_id, recorded_by)
			VALUES ($1, $2, 'CREDIT', $3, $4, '2026-12-10', '2026-12-10', 'bank-statement-line:x', $5, 'ev', 'ops')`,
			"exactly the transfer's amount", []any{x.tenantID, tr.TransferID, x.tgtEntity, x.tgt, c.settlementID}},
		{"a debit naming another entity", `INSERT INTO treasury_transfer_leg_evidence (tenant_id, transfer_id, leg, legal_entity_id, bank_account_id,
			booking_date, evidence_reference, payment_id, source_event_id, recorded_by)
			VALUES ($1, $2, 'DEBIT', $3, $4, '2026-12-10', 'bank-statement-line:y', $5, 'ev', 'ops')`,
			"names its account's legal entity", []any{x.tenantID, tr.TransferID, uuid.NewString(), x.src, "pay-" + tr.TransferID}},
		{"a credit of another amount", insertCredit, "exactly the transfer's amount", []any{x.tenantID, tr.TransferID, x.tgtEntity, x.tgt, wrong.settlementID}},
		{"a credit into the paying account", insertCredit, "exactly the transfer's amount", []any{x.tenantID, tr.TransferID, x.srcEntity, x.src, c.settlementID}},
		{"another tenant's leg", insertCredit, "transfer's tenant", []any{uuid.NewString(), tr.TransferID, x.tgtEntity, x.tgt, c.settlementID}},
		{"a debit of another payment", `INSERT INTO treasury_transfer_leg_evidence (tenant_id, transfer_id, leg, legal_entity_id, bank_account_id,
			booking_date, evidence_reference, payment_id, source_event_id, recorded_by)
			VALUES ($1, $2, 'DEBIT', $3, $4, '2026-12-10', 'bank-statement-line:x', 'pay-other', 'ev', 'ops')`,
			"payment that settled", []any{x.tenantID, tr.TransferID, x.srcEntity, x.src}},
	} {
		if err := exec(k.sql, k.args...); err == nil || !strings.Contains(err.Error(), k.want) {
			t.Errorf("%s: %v", k.name, err)
		}
	}
	// Control: the right credit passes; then a second live one is refused.
	if err := exec(insertCredit, x.tenantID, tr.TransferID, x.tgtEntity, x.tgt, c.settlementID); err != nil {
		t.Fatalf("control: %v", err)
	}
	if _, _, err := x.link(tr.TransferID, c.settlementID, "treasury-ops-1"); err != nil {
		t.Fatal(err)
	}
	c2 := x.credit(uuid.NewString(), nil)
	if err := exec(insertCredit, x.tenantID, tr.TransferID, x.tgtEntity, x.tgt, c2.settlementID); err == nil || !strings.Contains(err.Error(), "already evidenced") {
		t.Fatalf("a second live credit: %v", err)
	}
}

func TestTR05c3_MigrationDownAndUp(t *testing.T) {
	x := newC3(t)
	x.credit(uuid.NewString(), nil)
	tr := x.submitted(true)
	x.settle(uuid.NewString(), "settled", tr.TransferID, "line-1", "2026-12-10", ds("2026-12-10"))
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000037_transfer_leg_evidence.down.sql"), read("000037_transfer_leg_evidence.up.sql")
	bg := context.Background()
	run := func(stmts ...string) error {
		tx, err := testPool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(bg) //nolint:errcheck // never committed
		for _, q := range stmts {
			if _, err := tx.Exec(bg, q); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000037 down refused") {
		t.Fatalf("down with a credit recorded: %v", err)
	}
	replica := `SET LOCAL session_replication_role = replica`
	origin := `SET LOCAL session_replication_role = origin`
	noCredits, noLegs := `DELETE FROM treasury_inbound_transfer_credits`, `DELETE FROM treasury_transfer_leg_evidence`
	if err := run(replica, noCredits, origin, down); err == nil || !strings.Contains(err.Error(), "000037 down refused") {
		t.Fatalf("down with only a debit leg recorded: %v", err)
	}
	// Run by the tables' owner without an RLS bypass and no tenant: row security is lifted first, so it still sees the
	// credit and refuses.
	if _, err := testPool.Exec(bg, `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr05c3_owner') THEN
		CREATE ROLE tr05c3_owner NOSUPERUSER NOBYPASSRLS; END IF; END $$`); err != nil {
		t.Fatal(err)
	}
	asOwner := []string{replica, noLegs, origin,
		`ALTER TABLE treasury_inbound_transfer_credits OWNER TO tr05c3_owner`,
		`ALTER TABLE treasury_inbound_transfer_credit_reversals OWNER TO tr05c3_owner`,
		`ALTER TABLE treasury_transfer_leg_evidence OWNER TO tr05c3_owner`,
		`SET LOCAL ROLE tr05c3_owner`, down}
	if err := run(asOwner...); err == nil || !strings.Contains(err.Error(), "000037 down refused") {
		t.Fatalf("down as the owner with a credit recorded: %v", err)
	}
	if err := run(replica, noLegs, noCredits, origin, down, up, up); err != nil {
		t.Fatalf("down/up/up: %v", err)
	}
}
