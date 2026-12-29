//go:build integration

package store_test

// Tracker TR-08 (directive ZS-FIN-CTO-002 T11; migration 000030): a cash position records how it translated other
// currencies, what it could not translate, and is never published while partial.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// tr08Account is an ACTIVE, attested account of the entity in currency, with an approved restriction of amount in
// that currency when amount is not empty.
func tr08Account(t *testing.T, ctx context.Context, tenantID, entity, currency string, amount domain.Decimal) string {
	t.Helper()
	acct := newTestAccount(tenantID, entity)
	acct.CurrencyCode = currency
	if _, err := createBankAccount(t, testStore, ctx, acct); err != nil {
		t.Fatalf("create account: %v", err)
	}
	attestAccount(t, tenantID, acct.BankAccountID)
	if amount != "" {
		if _, err := testPool.Exec(context.Background(), `
			INSERT INTO bank_account_restriction_requests (
				request_id, tenant_id, legal_entity_id, bank_account_id, action, restriction_type, currency_code, amount,
				excluded_by_bank, effective_from, evidence_ref, reason, status, proposed_by_principal_id,
				decided_by_principal_id, decided_at, request_key, request_hash)
			VALUES (gen_random_uuid(), $1, $2, $3::uuid, 'RESTRICT', 'PLEDGE', $4, $5::numeric, false, DATE '2000-01-01',
			        'tr08-pledge-' || $3, 'test fixture', 'APPROVED', 'fixture-proposer', 'fixture-approver', now(),
			        'tr08-restrict-' || $3, 'fixture')`,
			tenantID, entity, acct.BankAccountID, currency, string(amount)); err != nil {
			t.Fatalf("seed restriction: %v", err)
		}
	}
	return acct.BankAccountID
}

func tr08Calc(tr *domain.CashTranslation, bank domain.Decimal) domain.CashPositionCalculation {
	return domain.CashPositionCalculation{BankBalance: bank, PendingAPCommitments: "0", PayrollObligations: "0", TaxLiabilities: "0",
		AsOfTimestamp: time.Now().UTC(), FXRateVersion: domain.CashTranslationPolicyVersion, Translation: tr,
		AccountBreakdown: []domain.CashPositionAccountLine{{BankAccountID: "acct-1", Balance: bank, AsOfTimestamp: time.Now().UTC(), Currency: "USD"}}}
}

func tr08Translation(rates map[string]domain.Decimal, exclusions ...domain.TranslationExclusion) *domain.CashTranslation {
	tr := &domain.CashTranslation{PolicyVersion: domain.CashTranslationPolicyVersion, ReportingMinorUnits: 2,
		Rates: map[string]domain.TranslationRate{}, NativeBankTotals: map[string]domain.Decimal{"USD": "1000"},
		Exclusions: append([]domain.TranslationExclusion{}, exclusions...), RoundingResidual: "0"}
	for c, r := range rates {
		tr.Rates[c] = domain.TranslationRate{RateID: "ref03:obs-" + c, Source: "REF-03", RateType: "SPOT", Base: c, Quote: "USD", Rate: r}
	}
	return tr
}

func tr08Params(tenantID, entity string) domain.CalculateCashPositionParams {
	return domain.CalculateCashPositionParams{TenantID: tenantID, LegalEntityID: entity, ReportingCurrency: "USD", ActorPrincipalID: "analyst-1", CorrelationID: "tr08"}
}

var tr08GBPExcluded = domain.TranslationExclusion{BankAccountID: "acct-gbp", AccountName: "GBP ops", Currency: "GBP", NativeBalance: "50",
	AsOfTimestamp: time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), Reason: domain.TranslationRateMissing, Detail: "no rate"}

// Restrictions are deducted in every counted currency, translated at the same rates as the balances, their exact sum
// rounded once; an excluded currency's restrictions are excluded with its balance. The record keeps the translation.
func TestTR08_RestrictionsAreTranslatedLikeTheBalances(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	tr08Account(t, ctx, tenantID, entity, "USD", "200.004")
	tr08Account(t, ctx, tenantID, entity, "EUR", "100.003")
	tr08Account(t, ctx, tenantID, entity, "GBP", "999")

	tr := tr08Translation(map[string]domain.Decimal{"EUR": "1.1"}, tr08GBPExcluded)
	tr.NativeBankTotals["EUR"], tr.NativeBankTotals["GBP"] = "10", "50"
	tr.RoundingResidual = "-0.01"
	snap, err := testStore.CreateCashPositionSnapshot(ctx, tr08Params(tenantID, entity), tr08Calc(tr, "1000"))
	if err != nil {
		t.Fatal(err)
	}
	// 200.004 + 100.003*1.1 (110.0033) = 310.0073 -> 310.01; GBP's 999 is not deducted.
	if snap.RestrictedAmount != "310.01" || snap.AvailableCash != "689.99" || snap.RestrictionsUnknown {
		t.Fatalf("restricted %s available %s unknown %v", snap.RestrictedAmount, snap.AvailableCash, snap.RestrictionsUnknown)
	}
	got, err := testStore.GetCashPositionSnapshot(ctx, tenantID, snap.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.TranslationPartial || got.TranslationPolicyVersion != domain.CashTranslationPolicyVersion || got.TranslationRoundingResidual != "-0.01" ||
		got.NativeBankTotals["GBP"] != "50" || got.NativeBankTotals["EUR"] != "10" || len(got.TranslationExclusions) != 1 ||
		got.TranslationExclusions[0] != tr08GBPExcluded {
		t.Fatalf("recorded translation %+v", got)
	}
	var partial, policy string
	if err := testPool.QueryRow(context.Background(), `SELECT convert_from(payload, 'UTF8')::jsonb->'data'->>'translation_partial',
		       convert_from(payload, 'UTF8')::jsonb->'data'->>'translation_policy_version'
		FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = 'com.zoikosuite.treasury.cash-position.calculated'`, snap.SnapshotID).Scan(&partial, &policy); err != nil ||
		partial != "true" || policy != domain.CashTranslationPolicyVersion {
		t.Fatalf("calculated event translation_partial %q policy %q (%v)", partial, policy, err)
	}

	// An unattested account in a translated currency makes the restrictions unknown, as in the reporting currency.
	acct := newTestAccount(tenantID, entity)
	acct.CurrencyCode = "EUR"
	if _, err := createBankAccount(t, testStore, ctx, acct); err != nil {
		t.Fatal(err)
	}
	if snap, err = testStore.CreateCashPositionSnapshot(ctx, tr08Params(tenantID, entity), tr08Calc(tr08Translation(map[string]domain.Decimal{"EUR": "1.1"}), "1000")); err != nil || !snap.RestrictionsUnknown {
		t.Fatalf("unattested EUR account: %+v %v", snap, err)
	}
	// Unknown in the reporting currency stays unknown when a translated currency is known.
	other := uuid.NewString()
	usd := newTestAccount(tenantID, other)
	if _, err := createBankAccount(t, testStore, ctx, usd); err != nil {
		t.Fatal(err)
	}
	tr08Account(t, ctx, tenantID, other, "EUR", "")
	if snap, err = testStore.CreateCashPositionSnapshot(ctx, tr08Params(tenantID, other), tr08Calc(tr08Translation(map[string]domain.Decimal{"EUR": "1.1"}), "1000")); err != nil || !snap.RestrictionsUnknown {
		t.Fatalf("unattested USD account, attested EUR: %+v %v", snap, err)
	}
	// Not translated (no rate): it does not count, so it is not unknown either.
	if snap, err = testStore.CreateCashPositionSnapshot(ctx, tr08Params(tenantID, entity), tr08Calc(tr08Translation(nil), "1000")); err != nil || snap.RestrictionsUnknown || snap.RestrictedAmount != "200.004" {
		t.Fatalf("USD only: %+v %v", snap, err)
	}
}

// A position calculated without translation (a caller that composes one currency) records none.
func TestTR08_AnUntranslatedPositionRecordsNoTranslation(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	calc := tr08Calc(nil, "10")
	calc.FXRateVersion = ""
	snap, err := testStore.CreateCashPositionSnapshot(ctx, tr08Params(tenantID, entity), calc)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := testStore.GetCashPositionSnapshot(ctx, tenantID, snap.SnapshotID)
	if got.TranslationPartial || got.TranslationPolicyVersion != "" || got.TranslationRoundingResidual != "" || len(got.NativeBankTotals) != 0 || got.TranslationExclusions == nil {
		t.Fatalf("untranslated %+v", got)
	}
	if _, err := testStore.PublishCashPositionSnapshot(ctx, domain.PublishCashPositionParams{TenantID: tenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: "publisher-1"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

// A partial position is never published: not by the publish route, and not by a recalculation, which supersedes the
// prior position but leaves the partial one CALCULATED.
func TestTR08_APartialPositionIsNeverPublished(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	tr08Account(t, ctx, tenantID, entity, "USD", "")
	partial := tr08Translation(nil, tr08GBPExcluded)

	snap, err := testStore.CreateCashPositionSnapshot(ctx, tr08Params(tenantID, entity), tr08Calc(partial, "1000"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.PublishCashPositionSnapshot(ctx, domain.PublishCashPositionParams{TenantID: tenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: "publisher-1"}); !errors.Is(err, domain.ErrCashPositionTranslationPartial) {
		t.Fatalf("publish partial: %v", err)
	}
	if got, _ := testStore.GetCashPositionSnapshot(ctx, tenantID, snap.SnapshotID); got.Status != domain.CashPositionCalculated {
		t.Fatalf("status %s", got.Status)
	}
	// The publish UPDATE itself matches no partial row: it reports nothing to publish, not a refused write.
	if err := testStore.PublishCashPositionTxForTest(ctx, tenantID, snap.SnapshotID, "publisher-1"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("publish UPDATE on a partial position: %v, want no row", err)
	}

	complete, err := testStore.RecalculateCashPosition(ctx, tr08Params(tenantID, entity), tr08Calc(tr08Translation(nil), "1000"))
	if err != nil || complete.Status != domain.CashPositionPublished {
		t.Fatalf("complete recalculation: %+v %v", complete, err)
	}
	rec, err := testStore.RecalculateCashPosition(ctx, tr08Params(tenantID, entity), tr08Calc(partial, "1000"))
	if err != nil || rec.Status != domain.CashPositionCalculated || !rec.TranslationPartial {
		t.Fatalf("partial recalculation: %+v %v", rec, err)
	}
	for _, e := range tr19Events(t, ctx, tenantID, rec.SnapshotID) {
		if strings.Contains(e, "published") {
			t.Fatalf("a partial recalculation emitted %s", e)
		}
	}
}

// Raw SQL cannot publish a partial position, record one without saying what it excluded or under which policy, or
// change what a position recorded.
func TestTR08_TheDatabaseHoldsTheRules(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	snap, err := testStore.CreateCashPositionSnapshot(ctx, tr08Params(tenantID, entity), tr08Calc(tr08Translation(map[string]domain.Decimal{"EUR": "1.1"}, tr08GBPExcluded), "1000"))
	if err != nil {
		t.Fatal(err)
	}
	insert := func(status, extra, values string) string {
		published := ""
		publishedVals := ""
		if status == "PUBLISHED" {
			published, publishedVals = ", published_by_principal_id, published_at", ", 'p', now()"
		}
		return `INSERT INTO cash_position_snapshots (snapshot_id, tenant_id, legal_entity_id, reporting_currency, as_of_timestamp, bank_balance,
			restricted_amount, pending_ap_commitments, payroll_obligations, tax_liabilities, available_cash, account_breakdown, status,
			has_stale_component, calculated_by_principal_id, restrictions_unknown` + extra + published + `) VALUES (gen_random_uuid(), '` + tenantID + `', '` + entity +
			`', 'USD', now(), 0, 0, 0, 0, 0, 0, '[]', '` + status + `', false, 'p', false` + values + publishedVals + `)`
	}
	const cols = `, translation_policy_version, native_bank_totals, translation_exclusions, translation_partial, translation_rounding_residual`
	excl := `'[{"currency":"GBP","reason":"RATE_MISSING"}]'`
	for name, tc := range map[string]struct{ q, want string }{
		"publish a partial position":  {insert("PUBLISHED", cols, `, 'v1', '{}', `+excl+`, true, 0`), "cash_position_published_translation_complete"},
		"partial without exclusions":  {insert("CALCULATED", cols, `, 'v1', '{}', '[]', true, 0`), "cash_position_translation_partial_listed"},
		"exclusions but not partial":  {insert("CALCULATED", cols, `, 'v1', '{}', `+excl+`, false, 0`), "cash_position_translation_partial_listed"},
		"partial without a policy":    {insert("CALCULATED", cols, `, NULL, '{}', `+excl+`, true, NULL`), "cash_position_translation_has_policy"},
		"a residual without a policy": {insert("CALCULATED", cols, `, NULL, '{}', '[]', false, 0.01`), "cash_position_translation_has_policy"},
		"native totals not an object": {insert("CALCULATED", cols, `, 'v1', '[]', '[]', false, 0`), "cash_position_translation_shape"},
		"exclusions not an array":     {insert("CALCULATED", cols, `, 'v1', '{}', '{}', false, 0`), "cash_position_translation_shape"},
		"unpartial a recorded one":    {`UPDATE cash_position_snapshots SET translation_partial = false, translation_exclusions = '[]' WHERE snapshot_id = '` + snap.SnapshotID + `'`, "immutable once written"},
		"change its native totals":    {`UPDATE cash_position_snapshots SET native_bank_totals = '{"USD":"1"}' WHERE snapshot_id = '` + snap.SnapshotID + `'`, "immutable once written"},
		"change its policy":           {`UPDATE cash_position_snapshots SET translation_policy_version = 'other' WHERE snapshot_id = '` + snap.SnapshotID + `'`, "immutable once written"},
		"change what it excluded":     {`UPDATE cash_position_snapshots SET translation_exclusions = '[{"currency":"CHF"}]' WHERE snapshot_id = '` + snap.SnapshotID + `'`, "immutable once written"},
		"change its residual":         {`UPDATE cash_position_snapshots SET translation_rounding_residual = 1 WHERE snapshot_id = '` + snap.SnapshotID + `'`, "immutable once written"},
		"publish it by raw SQL":       {`UPDATE cash_position_snapshots SET status = 'PUBLISHED', published_by_principal_id = 'p', published_at = now() WHERE snapshot_id = '` + snap.SnapshotID + `'`, "cash_position_published_translation_complete"},
	} {
		_, err := testPool.Exec(context.Background(), tc.q)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// The same writes, made valid, are accepted: the refusals above are the rules.
	for name, q := range map[string]string{
		"a partial position, CALCULATED":   insert("CALCULATED", cols, `, 'v1', '{"GBP":"50"}', `+excl+`, true, NULL`),
		"a complete translated, PUBLISHED": insert("PUBLISHED", cols, `, 'v1', '{"EUR":"5"}', '[]', false, -0.01`),
		"a legacy row":                     insert("PUBLISHED", "", ""),
	} {
		if _, err := testPool.Exec(context.Background(), q); err != nil {
			t.Errorf("%s (control): %v", name, err)
		}
	}
}

// Migration 000030 down is refused once a position recorded its translation; without one it reverts, and up applies
// again. Run in a transaction that is rolled back.
func TestTR08_MigrationDownAndUp(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.NewString(), uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	if _, err := testStore.CreateCashPositionSnapshot(ctx, tr08Params(tenantID, entity), tr08Calc(tr08Translation(map[string]domain.Decimal{"EUR": "1.1"}), "1000")); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000030_cash_position_translation.down.sql"), read("000030_cash_position_translation.up.sql")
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
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000030 down refused") {
		t.Fatalf("down with a recorded translation: %v", err)
	}
	if err := run(`SET LOCAL session_replication_role = replica`, `DELETE FROM cash_position_snapshots`, down, up, down); err != nil {
		t.Fatalf("down/up/down: %v", err)
	}
	// After down, the 000027 immutability rule is back: figures still cannot change.
	if err := run(`SET LOCAL session_replication_role = replica`, `DELETE FROM cash_position_snapshots`, down,
		`SET LOCAL session_replication_role = origin`,
		`INSERT INTO cash_position_snapshots (snapshot_id, tenant_id, legal_entity_id, reporting_currency, as_of_timestamp, bank_balance, restricted_amount, pending_ap_commitments, payroll_obligations, tax_liabilities, available_cash, account_breakdown, status, has_stale_component, calculated_by_principal_id, restrictions_unknown) VALUES ('`+uuid.NewString()+`', '`+tenantID+`', '`+entity+`', 'USD', now(), 1, 0, 0, 0, 0, 1, '[]', 'CALCULATED', false, 'p', false)`,
		`UPDATE cash_position_snapshots SET bank_balance = 2`); err == nil || !strings.Contains(err.Error(), "immutable once written") {
		t.Fatalf("after down the figures must stay immutable: %v", err)
	}
}
