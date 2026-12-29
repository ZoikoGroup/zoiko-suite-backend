package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/exact"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

// Tracker PY-06: a NORMALIZED canonical transaction on an ACCEPTED statement is announced once as
// com.zoikosuite.banking.canonical-transaction.confirmed, whichever of normalize and accept comes last,
// carrying what payment-status-svc checks a payment against.

const confirmedType = "com.zoikosuite.banking.canonical-transaction.confirmed"

func TestConfirmedTransaction_AnnouncedWhenBothNormalizedAndAccepted(t *testing.T) {
	admin := openAdminPool(t)
	appPool := appRolePool(t, admin)
	verifyEventContracts(t, appPool)
	s := store.NewPgStore(appPool, store.WithEventRegion("uk"))
	const tenant = "tenant-py06-confirmed"
	ctx := middleware.WithTenant(context.Background(), tenant)
	connID := seedConnection(t, ctx, s, tenant)
	if _, err := s.CreateTransactionMapping(ctx, domain.CreateTransactionMappingParams{
		TenantID: tenant, BankCode: "PAY-OUT", Category: "PAYMENT_OUT", ActorPrincipalID: "ops-admin",
	}); err != nil {
		t.Fatalf("create mapping: %v", err)
	}

	confirmed := func(txnID string) []domain.CanonicalTransactionConfirmedEvent {
		t.Helper()
		rows, err := admin.Query(ctx, `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
			WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3`, tenant, txnID, confirmedType)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []domain.CanonicalTransactionConfirmedEvent
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var env struct {
				Data domain.CanonicalTransactionConfirmedEvent `json:"data"`
			}
			if err := json.Unmarshal([]byte(raw), &env); err != nil {
				t.Fatal(err)
			}
			out = append(out, env.Data)
		}
		return out
	}
	ingest := func(hash, closing string, lines ...domain.StatementLineIn) *domain.IngestStatementResult {
		t.Helper()
		r, err := s.IngestStatement(ctx, tenant, domain.IngestStatementLinesRequest{
			ConnectionID: connID, StatementFormat: domain.FormatBAI2, StatementDate: time.Now(), ContentHash: hash,
			OpeningBalance: exact.Must("0"), ClosingBalance: exact.Must(closing), Lines: lines,
		}, "auditor-1", "")
		if err != nil {
			t.Fatalf("ingest: %v", err)
		}
		return r
	}
	normalize := func(lineID string) *domain.CanonicalTransaction {
		t.Helper()
		r, err := s.NormalizeTransaction(ctx, domain.NormalizeTransactionParams{TenantID: tenant, StatementLineID: lineID, ActorPrincipalID: "ops-1"})
		if err != nil || r.Transaction == nil {
			t.Fatalf("normalize: %+v %v", r, err)
		}
		return r.Transaction
	}
	accept := func(statementID string) {
		t.Helper()
		if err := s.ValidateStatement(ctx, tenant, statementID, "actor", "corr", usd); err != nil {
			t.Fatalf("validate: %v", err)
		}
		if err := s.AcceptStatement(ctx, tenant, statementID, "actor", "corr"); err != nil {
			t.Fatalf("accept: %v", err)
		}
	}
	posted := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

	// Normalized before acceptance: nothing yet; acceptance announces it, with every field.
	early := ingest("hash-py06-early", "-1240.40",
		domain.StatementLineIn{PostedDate: posted, Amount: exact.Must("-1250.40"), Currency: "USD", BankCode: "PAY-OUT", RawReference: "E2E-REF-1"},
		domain.StatementLineIn{PostedDate: posted, Amount: exact.Must("10"), Currency: "USD", BankCode: "UNMAPPED"})
	txn := normalize(early.Lines[0].LineID)
	if got := confirmed(txn.TransactionID); len(got) != 0 {
		t.Fatalf("announced before the statement was accepted: %+v", got)
	}
	accept(early.Statement.StatementID)
	got := confirmed(txn.TransactionID)
	if len(got) != 1 {
		t.Fatalf("expected one confirmed event at acceptance, got %d", len(got))
	}
	ev := got[0]
	if ev.Amount != "-1250.4" || ev.Currency != "USD" || ev.RawReference != "E2E-REF-1" || ev.BankAccountID != "acct-x" ||
		ev.LegalEntityID != "le-x" || ev.StatementID != early.Statement.StatementID || ev.StatementLineID != early.Lines[0].LineID ||
		ev.ConnectionID != connID || ev.TenantID != tenant || !ev.TransactionDate.Equal(posted) {
		t.Fatalf("confirmed event fields: %+v", ev)
	}
	var lineEvents int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM eventing_outbox WHERE tenant_id = $1 AND event_type = $2`, tenant, confirmedType).Scan(&lineEvents); err != nil {
		t.Fatal(err)
	}
	if lineEvents != 1 {
		t.Fatalf("the unmapped (never normalized) line must not be announced: %d confirmed events", lineEvents)
	}

	// Normalized after acceptance: announced by the normalize itself.
	late := ingest("hash-py06-late", "-75", domain.StatementLineIn{PostedDate: posted, Amount: exact.Must("-75"), Currency: "USD", BankCode: "PAY-OUT", RawReference: "E2E-REF-2"})
	accept(late.Statement.StatementID)
	lateTxn := normalize(late.Lines[0].LineID)
	if got := confirmed(lateTxn.TransactionID); len(got) != 1 || got[0].Amount != "-75" || got[0].RawReference != "E2E-REF-2" {
		t.Fatalf("expected one confirmed event at normalize after acceptance, got %+v", got)
	}

	// A re-normalization on an accepted statement announces the superseding transaction, same raw facts.
	renorm, err := s.ReNormalizeTransaction(ctx, domain.ReNormalizeTransactionParams{
		TenantID: tenant, PriorTransactionID: lateTxn.TransactionID, Category: "PAYMENT_OUT", ActorPrincipalID: "ops-1",
	})
	if err != nil {
		t.Fatalf("renormalize: %v", err)
	}
	if got := confirmed(renorm.TransactionID); len(got) != 1 || got[0].StatementLineID != late.Lines[0].LineID || got[0].Amount != "-75" {
		t.Fatalf("expected the superseding transaction announced with the same line facts, got %+v", got)
	}
}
