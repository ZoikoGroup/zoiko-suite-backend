//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// TR-16 (A28): every treasury transfer event names the paying legal entity
// and the transfer's correlation id, carries its actor, and the ledger and
// intercompany steps are events too.

type tr16Event struct {
	Type          string         `json:"type"`
	LegalEntityID string         `json:"legalentityid"`
	CorrelationID string         `json:"correlationid"`
	ActorID       string         `json:"actorid"`
	Data          map[string]any `json:"data"`
}

func tr16Events(t *testing.T, ctx context.Context, tenantID, transferID string) []tr16Event {
	t.Helper()
	rows, err := testPool.Query(ctx, `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		WHERE tenant_id = $1 AND aggregate_id = $2 ORDER BY created_at, event_id`, tenantID, transferID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []tr16Event
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var e tr16Event
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func tr16LegalEntity(t *testing.T, ctx context.Context, accountID string) string {
	t.Helper()
	var le string
	if err := testPool.QueryRow(ctx, `SELECT legal_entity_id FROM bank_accounts WHERE bank_account_id = $1`, accountID).Scan(&le); err != nil {
		t.Fatal(err)
	}
	return le
}

const tr16Prefix = "com.zoikosuite.treasury.treasury-transfer."

// A cross-entity transfer from creation to intercompany pairing: every event
// names the source account's legal entity and the transfer's correlation id,
// and each step's actor is the principal who took it.
func TestTR16_CrossEntityLifecycleEventsAreComplete(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	authorized := approvedAndAuthorizedCrossEntity(t, ctx, tenantID, "corr-tr16-cross")
	id := authorized.TransferID
	if _, err := testStore.MarkTransferSubmitted(ctx, tenantID, id, "attempt-77", "executor-9", storeTestRail); err != nil {
		t.Fatal(err)
	}
	recordSettlement(t, tenantID, id) // T8: the ledger steps follow settlement
	if _, err := testStore.MarkTransferLedgerPosted(ctx, tenantID, id, "journal-77", "executor-9"); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferIntercompanyPaired(ctx, tenantID, id, "ic-77", "executor-9"); err != nil {
		t.Fatal(err)
	}

	sourceEntity := tr16LegalEntity(t, ctx, authorized.SourceBankAccountID)
	if sourceEntity == tr16LegalEntity(t, ctx, authorized.TargetBankAccountID) {
		t.Fatal("fixture: the transfer must cross entities")
	}
	want := []struct{ fact, actor string }{
		{"created", "maker-1"}, {"approved", "checker-1"}, {"authorized", "authorizer-1"},
		{"submitted", "executor-9"}, {"ledger-posted", "executor-9"}, {"intercompany-paired", "executor-9"},
	}
	events := tr16Events(t, ctx, tenantID, id)
	if len(events) != len(want) {
		t.Fatalf("%d events, want %d: %+v", len(events), len(want), events)
	}
	for i, w := range want {
		e := events[i]
		if e.Type != tr16Prefix+w.fact {
			t.Errorf("event %d is %s, want %s", i, e.Type, w.fact)
		}
		if e.LegalEntityID != sourceEntity {
			t.Errorf("%s: legal entity %q, want the source account's %q", w.fact, e.LegalEntityID, sourceEntity)
		}
		if e.CorrelationID != "corr-tr16-cross" {
			t.Errorf("%s: correlation id %q, want the transfer's", w.fact, e.CorrelationID)
		}
		if e.ActorID != w.actor {
			t.Errorf("%s: actor %q, want %q", w.fact, e.ActorID, w.actor)
		}
	}
	if d := events[3].Data; d["payment_attempt_id"] != "attempt-77" {
		t.Errorf("submitted data %v: want the payment attempt id", d)
	}
	if d := events[4].Data; d["source_journal_id"] != "journal-77" || d["currency_code"] != "USD" || d["amount"] == nil ||
		d["accounting_basis"] != "SETTLEMENT" || d["settled_at"] == nil || d["settlement_payment_id"] != "pay-test" {
		t.Errorf("ledger-posted data %v", d)
	}
	if d := events[5].Data; d["intercompany_entry_id"] != "ic-77" || d["source_journal_id"] != "journal-77" {
		t.Errorf("intercompany-paired data %v", d)
	}
}

// Rejection and cancellation (before submission, and as a resolution of a
// returned transfer) name the principal who acted, in the envelope and in
// the payload.
func TestTR16_RejectAndCancelNameTheirActor(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	src, tgt := seedTransferPair(t, ctx, tenantID)
	sourceEntity := tr16LegalEntity(t, ctx, src)
	create := func(corr string) *domain.TreasuryTransfer {
		tr, _, err := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
			TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt, Amount: "10", CurrencyCode: "USD",
			CorrelationID: corr, MakerPrincipalID: "maker-1", ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	last := func(id string) tr16Event {
		events := tr16Events(t, ctx, tenantID, id)
		return events[len(events)-1]
	}

	rejected := create("corr-tr16-reject")
	if _, err := testStore.RejectTreasuryTransfer(ctx, domain.RejectTreasuryTransferParams{TenantID: tenantID, TransferID: rejected.TransferID, CheckerPrincipalID: "checker-2", Reason: "wrong account"}); err != nil {
		t.Fatal(err)
	}
	if e := last(rejected.TransferID); e.Type != tr16Prefix+"rejected" || e.ActorID != "checker-2" || e.CorrelationID != "corr-tr16-reject" || e.LegalEntityID != sourceEntity {
		t.Errorf("rejected: %+v", e)
	}

	cancelled := create("corr-tr16-cancel")
	if _, err := testStore.CancelBeforeSubmission(ctx, domain.CancelBeforeSubmissionParams{TenantID: tenantID, TransferID: cancelled.TransferID, Reason: "not needed", ActorPrincipalID: "maker-1"}); err != nil {
		t.Fatal(err)
	}
	if e := last(cancelled.TransferID); e.Type != tr16Prefix+"cancelled" || e.Data["actor_principal"] != "maker-1" || e.CorrelationID != "corr-tr16-cancel" || e.LegalEntityID != sourceEntity {
		t.Errorf("cancelled before submission: %+v", e)
	}

	returned := create("corr-tr16-resolve")
	if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: returned.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferSubmitted(ctx, tenantID, returned.TransferID, "attempt-r", "executor-1", storeTestRail); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferReturned(ctx, domain.MarkTransferReturnedParams{TenantID: tenantID, TransferID: returned.TransferID, Reason: "account closed", ActorPrincipalID: "ops-1"}); err != nil {
		t.Fatal(err)
	}
	if e := last(returned.TransferID); e.Type != tr16Prefix+"returned" || e.ActorID != "ops-1" || e.Data["actor_principal"] != "ops-1" {
		t.Errorf("returned: %+v", e)
	}
	if _, err := testStore.ResolveTreasuryTransfer(ctx, domain.ResolveTreasuryTransferParams{TenantID: tenantID, TransferID: returned.TransferID, Resolution: domain.ResolutionCancel, Note: "closed account", ActorPrincipalID: "ops-2"}); err != nil {
		t.Fatal(err)
	}
	if e := last(returned.TransferID); e.Type != tr16Prefix+"cancelled" || e.ActorID != "ops-2" || e.Data["actor_principal"] != "ops-2" {
		t.Errorf("cancelled by resolution: actor %q, payload actor %v; want ops-2 (not the maker)", e.ActorID, e.Data["actor_principal"])
	}
}

// A transfer created before correlation ids were required is traced by its
// id rather than by an empty correlation id.
func TestTR16_ATransferWithoutACorrelationIDIsTracedByItsID(t *testing.T) {
	ctx, tenantID, src, tgt := tr15Fixture(t)
	tr := tr15Create(t, ctx, tenantID, src, tgt, "corr-tr16-legacy", tr15ValueDate, tr15Purpose, false)
	if _, err := testPool.Exec(ctx, `UPDATE treasury_transfers SET correlation_id = '' WHERE transfer_id = $1`, tr.TransferID); err != nil {
		t.Fatal(err)
	}
	if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatal(err)
	}
	events := tr16Events(t, ctx, tenantID, tr.TransferID)
	if e := events[len(events)-1]; e.Type != tr16Prefix+"approved" || e.CorrelationID != tr.TransferID {
		t.Fatalf("approved: correlation id %q, want the transfer id %q", e.CorrelationID, tr.TransferID)
	}
}
