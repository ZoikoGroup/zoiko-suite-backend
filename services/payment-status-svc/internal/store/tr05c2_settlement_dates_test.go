//go:build integration

package store_test

// TR-05c2: a payment settled or confirmed by a bank statement line keeps that line's booking date, the bank's value
// date (when the bank gave one) and the line, on the payment and in the events whoever posts on the settlement reads.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/store"
)

func sp(s string) *string { return &s }

func deref(p *string) string {
	if p == nil {
		return "<none>"
	}
	return *p
}

// stateEvents is the data of every outbox event of one type for a payment, oldest first.
func stateEvents(t *testing.T, tenant, paymentID, eventType string) []map[string]any {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3 ORDER BY created_at`, tenant, paymentID, eventType)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var payload string
		require.NoError(t, rows.Scan(&payload))
		var wire struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(payload), &wire))
		out = append(out, wire.Data)
	}
	require.NoError(t, rows.Err())
	return out
}

// field is what an event's data carries as key: its text, or "<none>" when absent. Never null or "".
func field(t *testing.T, data map[string]any, key string) string {
	t.Helper()
	v, ok := data[key]
	if !ok {
		return "<none>"
	}
	s, isString := v.(string)
	require.True(t, isString && s != "", "%s must be text or absent, got %#v", key, v)
	return s
}

const (
	settledType   = "com.zoikosuite.banking.payment-execution-state.settled"
	evidencedType = "com.zoikosuite.banking.payment-execution-state.settlement-evidenced"
)

func TestTR05c2_AStatementSettlementKeepsTheLinesDates(t *testing.T) {
	for _, c := range []struct {
		name  string
		value *string
	}{{"dated", sp("2026-12-09")}, {"undated", nil}} {
		t.Run(c.name, func(t *testing.T) {
			f := newStmtFixture(t)
			l := f.line()
			l.ValueDate = c.value
			out, _ := f.apply(t, l)
			require.Equal(t, domain.MatchSettled, out)

			p := f.state(t)
			require.Equal(t, "2026-12-10", deref(p.SettlementBookingDate))
			require.Equal(t, deref(c.value), deref(p.SettlementValueDate), "the value date is the bank's or none, never the booking date")
			require.Equal(t, "bank-statement-line:"+l.StatementLineID, deref(p.SettlementEvidenceReference))

			ev := stateEvents(t, f.tenant, p.PaymentID, settledType)
			require.Len(t, ev, 1)
			require.Equal(t, "2026-12-10", field(t, ev[0], "SettlementBookingDate"))
			require.Equal(t, deref(c.value), field(t, ev[0], "SettlementValueDate"))
			require.Equal(t, "bank-statement-line:"+l.StatementLineID, field(t, ev[0], "SettlementEvidenceReference"))
			require.Empty(t, stateEvents(t, f.tenant, p.PaymentID, evidencedType), "a statement settlement says it once, on settled")

			var matchValue *string
			require.NoError(t, testPool.QueryRow(context.Background(), `SELECT to_char(value_date, 'YYYY-MM-DD') FROM statement_payment_matches
				WHERE tenant_id = $1 AND statement_line_id = $2`, f.tenant, l.StatementLineID).Scan(&matchValue))
			require.Equal(t, deref(c.value), deref(matchValue))

			// The finality evidence's hash: an undated line hashes exactly as before TR-05c2 (earlier hashes still
			// verify); a dated one also fingerprints the value date.
			facts := []string{l.TenantID, l.LegalEntityID, l.StatementID, l.StatementLineID, l.TransactionID, l.BankAccountID,
				l.TransactionDate.UTC().Format(time.RFC3339Nano), l.Amount, strings.ToUpper(l.Currency), l.RawReference}
			if c.value != nil {
				facts = append(facts, "value_date="+*c.value)
			}
			sum := sha256.Sum256([]byte(strings.Join(facts, "\x1f")))
			var hash string
			require.NoError(t, testPool.QueryRow(context.Background(), `SELECT evidence_hash FROM payment_finality_evidence
				WHERE tenant_id = $1 AND payment_id = $2`, f.tenant, p.PaymentID).Scan(&hash))
			require.Equal(t, hex.EncodeToString(sum[:]), hash)

			// Redelivery changes nothing and says nothing new.
			out, _ = f.apply(t, l)
			require.Equal(t, store.StatementDuplicate, out)
			require.Len(t, stateEvents(t, f.tenant, p.PaymentID, settledType), 1)
		})
	}
}

// A payment settled by hand (or by a provider) has no bank dates until a statement line confirms it; the
// confirmation records them once and announces them; a second line is a conflict and changes none of them.
func TestTR05c2_AConfirmationGivesAnEarlierSettlementItsDatesOnce(t *testing.T) {
	f := newStmtFixture(t)
	_, _, _, err := testStore.ConfirmSettlement(f.ctx, f.payment.PaymentID, confirmSettlementRequest(), "reviewer-1", "idem-"+uuid.NewString(), "corr")
	require.NoError(t, err)
	p := f.state(t)
	require.Nil(t, p.SettlementBookingDate)
	require.Nil(t, p.SettlementValueDate)
	require.Nil(t, p.SettlementEvidenceReference)
	settled := stateEvents(t, f.tenant, p.PaymentID, settledType)
	require.Len(t, settled, 1)
	require.Equal(t, "<none>", field(t, settled[0], "SettlementBookingDate"), "a manual settlement has no bank dates")

	l := f.line()
	l.ValueDate = sp("2026-12-11")
	out, _ := f.apply(t, l)
	require.Equal(t, domain.MatchConfirmed, out)
	p = f.state(t)
	require.Equal(t, "MANUAL_CONFIRMATION", p.FinalitySource, "the finality basis is not rewritten")
	require.Equal(t, "2026-12-10", deref(p.SettlementBookingDate))
	require.Equal(t, "2026-12-11", deref(p.SettlementValueDate))
	require.Equal(t, "bank-statement-line:"+l.StatementLineID, deref(p.SettlementEvidenceReference))
	ev := stateEvents(t, f.tenant, p.PaymentID, evidencedType)
	require.Len(t, ev, 1)
	require.Equal(t, "SETTLED", field(t, ev[0], "Status"))
	require.Equal(t, "2026-12-11", field(t, ev[0], "SettlementValueDate"))
	require.Equal(t, f.payment.SourceReference, field(t, ev[0], "SourceReference"))

	out, _ = f.apply(t, l)
	require.Equal(t, store.StatementDuplicate, out)
	other := f.line()
	other.ValueDate = sp("2026-12-12")
	out, _ = f.apply(t, other)
	require.Equal(t, domain.MatchConflict, out, "a second debit for the payment")
	p = f.state(t)
	require.Equal(t, "2026-12-11", deref(p.SettlementValueDate))
	require.Equal(t, "bank-statement-line:"+l.StatementLineID, deref(p.SettlementEvidenceReference))
	require.Len(t, stateEvents(t, f.tenant, p.PaymentID, evidencedType), 1)
}

// A payment later returned keeps the statement evidence of its settlement, and the returned event carries it.
func TestTR05c2_AReturnKeepsTheSettlementEvidence(t *testing.T) {
	f := newStmtFixture(t)
	l := f.line()
	l.ValueDate = sp("2026-12-09")
	out, _ := f.apply(t, l)
	require.Equal(t, domain.MatchSettled, out)
	returned, err := testStore.RecordReturn(f.ctx, f.payment.PaymentID, domain.RecordReturnRequest{ProviderEventRef: "evt-ret-" + uuid.NewString(), Reason: "returned by the bank"}, "actor-2")
	require.NoError(t, err)
	require.Equal(t, domain.StatusReturned, returned.Status)
	require.Equal(t, "2026-12-09", deref(returned.SettlementValueDate))
	ev := stateEvents(t, f.tenant, f.payment.PaymentID, "com.zoikosuite.banking.payment-execution-state.returned")
	require.Len(t, ev, 1)
	require.Equal(t, "2026-12-09", field(t, ev[0], "SettlementValueDate"))
}

// The database holds the rules itself: the evidence is set together, only on a settled (or returned) payment, and
// never rewritten once set.
func TestTR05c2_TheDatabaseKeepsTheSettlementEvidence(t *testing.T) {
	ctx := context.Background()
	f := newStmtFixture(t)
	exec := func(sql string, args ...any) error {
		tx, err := testPool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, sql, args...)
		return err
	}
	// Not settled yet: no evidence may be written.
	err := exec(`UPDATE payment_execution_states SET settlement_booking_date = '2026-12-10', settlement_evidence_reference = 'x' WHERE payment_id = $1`, f.payment.PaymentID)
	require.ErrorContains(t, err, "payment_settlement_evidence_shape")

	l := f.line()
	l.ValueDate = sp("2026-12-09")
	f.apply(t, l)
	for _, c := range []struct{ name, sql string }{
		{"another line", `UPDATE payment_execution_states SET settlement_evidence_reference = 'bank-statement-line:other' WHERE payment_id = $1`},
		{"another value date", `UPDATE payment_execution_states SET settlement_value_date = '2026-12-01' WHERE payment_id = $1`},
		{"value date removed", `UPDATE payment_execution_states SET settlement_value_date = NULL WHERE payment_id = $1`},
		{"another booking date", `UPDATE payment_execution_states SET settlement_booking_date = '2026-12-01' WHERE payment_id = $1`},
	} {
		require.ErrorContains(t, exec(c.sql, f.payment.PaymentID), "settlement evidence is recorded and can never change", c.name)
	}
	// Control: an unrelated write to the same row still passes.
	require.NoError(t, exec(`UPDATE payment_execution_states SET updated_at = NOW() WHERE payment_id = $1`, f.payment.PaymentID))

	g := newStmtFixture(t)
	_, _, _, err = testStore.ConfirmSettlement(g.ctx, g.payment.PaymentID, confirmSettlementRequest(), "reviewer-1", "idem-"+uuid.NewString(), "corr")
	require.NoError(t, err)
	for _, c := range []struct{ name, sql string }{
		{"a booking date without the line", `UPDATE payment_execution_states SET settlement_booking_date = '2026-12-10' WHERE payment_id = $1`},
		{"a value date alone", `UPDATE payment_execution_states SET settlement_value_date = '2026-12-10' WHERE payment_id = $1`},
		{"a blank line", `UPDATE payment_execution_states SET settlement_booking_date = '2026-12-10', settlement_evidence_reference = '' WHERE payment_id = $1`},
	} {
		require.ErrorContains(t, exec(c.sql, g.payment.PaymentID), "payment_settlement_evidence_shape", c.name)
	}
}

func TestTR05c2_Migration000011Down(t *testing.T) {
	ctx := context.Background()
	downSQL := readMigrationFile(t, "000011_statement_settlement_dates.down.sql")
	upSQL := readMigrationFile(t, "000011_statement_settlement_dates.up.sql")
	f := newStmtFixture(t)
	l := f.line()
	l.ValueDate = sp("2026-12-09")
	f.apply(t, l)

	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SAVEPOINT start`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, downSQL)
	require.ErrorContains(t, err, "cannot roll back 000011: a payment carries statement settlement evidence")
	_, err = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT start`)
	require.NoError(t, err)

	// Only a match's value date left: still refused.
	for _, stmt := range []string{
		`ALTER TABLE payment_execution_states DISABLE TRIGGER USER`,
		`UPDATE payment_execution_states SET settlement_booking_date = NULL, settlement_value_date = NULL, settlement_evidence_reference = NULL`,
		`ALTER TABLE payment_execution_states ENABLE TRIGGER USER`,
		`SAVEPOINT evidence_cleared`,
	} {
		_, err = tx.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	_, err = tx.Exec(ctx, downSQL)
	require.ErrorContains(t, err, "cannot roll back 000011: a statement match carries a bank value date")
	_, err = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT evidence_cleared`)
	require.NoError(t, err)

	for _, stmt := range []string{
		`ALTER TABLE statement_payment_matches DISABLE TRIGGER USER`,
		`UPDATE statement_payment_matches SET value_date = NULL`,
		`ALTER TABLE statement_payment_matches ENABLE TRIGGER USER`,
	} {
		_, err = tx.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	_, err = tx.Exec(ctx, downSQL)
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND
		((table_name = 'payment_execution_states' AND column_name LIKE 'settlement_%') OR (table_name = 'statement_payment_matches' AND column_name = 'value_date'))`).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname = 'trg_reject_settlement_evidence_rewrite'`).Scan(&n))
	require.Zero(t, n)

	_, err = tx.Exec(ctx, upSQL)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, upSQL)
	require.NoError(t, err, "up is re-runnable")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND
		((table_name = 'payment_execution_states' AND column_name LIKE 'settlement_%') OR (table_name = 'statement_payment_matches' AND column_name = 'value_date'))`).Scan(&n))
	require.Equal(t, 4, n)
}

// A migrator that may not bypass row security must not run 000011 down blind: under FORCE RLS its EXISTS checks would
// see no tenant's rows and drop the evidence. row_security = off makes Postgres refuse it outright instead.
func TestTR05c2_Migration000011DownRefusesABlindMigrator(t *testing.T) {
	ctx := context.Background()
	const role = "pss_migrator_tr05c2"
	_, err := testPool.Exec(ctx, `
		DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '`+role+`') THEN
		  CREATE ROLE `+role+` LOGIN PASSWORD 'migrator' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS; END IF; END $$;
		GRANT USAGE, CREATE ON SCHEMA public TO `+role+`;
		GRANT ALL ON ALL TABLES IN SCHEMA public TO `+role+`;
		ALTER TABLE payment_execution_states OWNER TO `+role+`;`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, `ALTER TABLE payment_execution_states OWNER TO postgres;`) })

	f := newStmtFixture(t)
	l := f.line()
	l.ValueDate = sp("2026-12-09")
	f.apply(t, l)

	pool := connectAs(t, role, "migrator")
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, readMigrationFile(t, "000011_statement_settlement_dates.down.sql"))
	require.ErrorContains(t, err, "row-level security")
	require.Equal(t, "2026-12-09", deref(f.state(t).SettlementValueDate), "nothing dropped")
}
