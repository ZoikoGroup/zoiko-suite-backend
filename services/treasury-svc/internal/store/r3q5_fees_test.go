//go:build integration

package store_test

// CTO directive ZS-FIN-CTO-003 Q5–Q7 (migration 000034): a transfer is approved only under an active fee policy or
// certified zero-fee route covering it; the approval fixes the cap and the maximum payer debit, which are reserved
// with the principal; the database holds the rules.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

func r5Params(tenantID, entity, bank, bearer, method string, max domain.Decimal) domain.ProposeFeePolicyParams {
	covered := ""
	if method == domain.FeeMethodCertifiedZero {
		covered = "all bank charges"
	}
	return domain.ProposeFeePolicyParams{TenantID: tenantID, LegalEntityID: entity, SourceBankID: bank, CurrencyCode: "USD", FeeCurrency: "USD",
		AmountMin: "0", AmountMax: "1000000", ChargeBearer: bearer, FeeMethod: method, MaxFee: max, EffectiveFrom: "2020-01-01", EffectiveTo: "2999-12-31",
		EvidenceRef: "fee-schedule-2026", ContractRef: "bank-agreement-77", CoveredFeeTypes: covered, Reason: "contractual tariff", ProposedBy: "treasurer-1", RequestKey: uuid.NewString()}
}

func r5Activate(t *testing.T, ctx context.Context, p domain.ProposeFeePolicyParams) *domain.FeePolicy {
	t.Helper()
	p, err := p.Validate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pol, _, err := testStore.ProposeFeePolicy(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	pol, err = testStore.DecideFeePolicy(ctx, domain.DecideFeePolicyParams{TenantID: p.TenantID, PolicyID: pol.PolicyID, DeciderID: "cfo-1", Approve: true})
	if err != nil {
		t.Fatal(err)
	}
	return pol
}

func bankOf(t *testing.T, tenantID, account string) string {
	t.Helper()
	var b string
	if err := testPool.QueryRow(context.Background(), `SELECT bank_identifier FROM bank_accounts WHERE tenant_id = $1 AND bank_account_id::text = $2`, tenantID, account).Scan(&b); err != nil {
		t.Fatal(err)
	}
	return b
}

type r5Fixture struct {
	ctx          context.Context
	tenantID     string
	src, tgt     string
	entity, bank string
}

func newR5(t *testing.T) *r5Fixture {
	t.Helper()
	cleanTables(t)
	tenantID := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	src, tgt := seedTransferPair(t, ctx, tenantID)
	f := &r5Fixture{ctx: ctx, tenantID: tenantID, src: src, tgt: tgt, entity: entityOf(t, tenantID, src), bank: bankOf(t, tenantID, src)}
	r3Enable(t, ctx, tenantID, f.entity, domain.TransferTypeSweep)
	return f
}

func (f *r5Fixture) create(t *testing.T, corr, bearer string, amount domain.Decimal) *domain.TreasuryTransfer {
	t.Helper()
	tr, _, err := testStore.CreateTreasuryTransfer(f.ctx, domain.CreateTreasuryTransferParams{TransferType: domain.TransferTypeSweep, ChargeBearer: bearer, ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: f.tenantID, SourceBankAccountID: f.src, TargetBankAccountID: f.tgt, Amount: amount, CurrencyCode: "USD", CorrelationID: corr, MakerPrincipalID: "maker-1"})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func (f *r5Fixture) approve(id string) (*domain.TreasuryTransfer, error) {
	return testStore.ApproveTreasuryTransfer(f.ctx, domain.ApproveTreasuryTransferParams{TenantID: f.tenantID, TransferID: id, CheckerPrincipalID: "checker-1", Rail: storeTestRail})
}

func TestR5_TheRegisterIsMakerCheckedAndNonOverlapping(t *testing.T) {
	f := newR5(t)
	p, err := r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5").Validate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pol, created, err := testStore.ProposeFeePolicy(f.ctx, p)
	if err != nil || !created || pol.Status != domain.FeePolicyPending || pol.MaxFee != "2.5" || pol.AmountMax != "1000000" {
		t.Fatalf("propose: %+v %v %v", pol, created, err)
	}
	if again, created, err := testStore.ProposeFeePolicy(f.ctx, p); err != nil || created || again.PolicyID != pol.PolicyID {
		t.Fatalf("replay: %+v %v %v", again, created, err)
	}
	other := p
	other.MaxFee = "9"
	if _, _, err := testStore.ProposeFeePolicy(f.ctx, other); !errors.Is(err, domain.ErrFeePolicyInvalid) {
		t.Fatalf("key reused for another proposal: %v", err)
	}
	if _, err := testStore.DecideFeePolicy(f.ctx, domain.DecideFeePolicyParams{TenantID: f.tenantID, PolicyID: pol.PolicyID, DeciderID: "treasurer-1", Approve: true}); !errors.Is(err, domain.ErrFeePolicySelfApproval) {
		t.Fatalf("self approval: %v", err)
	}
	if pol, err = testStore.DecideFeePolicy(f.ctx, domain.DecideFeePolicyParams{TenantID: f.tenantID, PolicyID: pol.PolicyID, DeciderID: "cfo-1", Approve: true}); err != nil || pol.Status != domain.FeePolicyActive {
		t.Fatalf("approve: %+v %v", pol, err)
	}
	if _, err := testStore.DecideFeePolicy(f.ctx, domain.DecideFeePolicyParams{TenantID: f.tenantID, PolicyID: pol.PolicyID, DeciderID: "cfo-2", Approve: true}); !errors.Is(err, domain.ErrFeePolicyNotPending) {
		t.Fatalf("decide twice: %v", err)
	}
	// A second policy over an overlapping band and window cannot be activated; another bearer can.
	p2 := r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "3")
	p2.AmountMin, p2.AmountMax = "500000", "2000000"
	p2, _ = p2.Validate(time.Now())
	second, _, err := testStore.ProposeFeePolicy(f.ctx, p2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.DecideFeePolicy(f.ctx, domain.DecideFeePolicyParams{TenantID: f.tenantID, PolicyID: second.PolicyID, DeciderID: "cfo-1", Approve: true}); !errors.Is(err, domain.ErrFeePolicyOverlap) {
		t.Fatalf("overlap: %v", err)
	}
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "BEN", "CAPPED", "3"))
	// A rejected one stays on record; revoking ends an active one once.
	rej, err := testStore.DecideFeePolicy(f.ctx, domain.DecideFeePolicyParams{TenantID: f.tenantID, PolicyID: second.PolicyID, DeciderID: "cfo-1", Note: "overlaps"})
	if err != nil || rej.Status != domain.FeePolicyRejected {
		// the earlier refusal left it pending
		t.Fatalf("reject: %+v %v", rej, err)
	}
	rv, err := testStore.RevokeFeePolicy(f.ctx, domain.RevokeFeePolicyParams{TenantID: f.tenantID, PolicyID: pol.PolicyID, RevokedBy: "cfo-1", Reason: "tariff changed"})
	if err != nil || rv.Status != domain.FeePolicyRevoked {
		t.Fatalf("revoke: %+v %v", rv, err)
	}
	if _, err := testStore.RevokeFeePolicy(f.ctx, domain.RevokeFeePolicyParams{TenantID: f.tenantID, PolicyID: pol.PolicyID, RevokedBy: "cfo-1", Reason: "again"}); !errors.Is(err, domain.ErrFeePolicyNotRevocable) {
		t.Fatalf("revoke twice: %v", err)
	}
	if _, err := testStore.RevokeFeePolicy(f.ctx, domain.RevokeFeePolicyParams{TenantID: f.tenantID, PolicyID: uuid.NewString(), RevokedBy: "cfo-1", Reason: "x"}); !errors.Is(err, domain.ErrFeePolicyNotFound) {
		t.Fatalf("revoke unknown: %v", err)
	}
	// With the overlapping policy gone, the replacement can be activated.
	r5Activate(t, f.ctx, p2WithKey(p2))
	list, _ := testStore.ListFeePolicies(f.ctx, f.tenantID, f.entity)
	if len(list) != 4 {
		t.Fatalf("list %d", len(list))
	}
}

func p2WithKey(p domain.ProposeFeePolicyParams) domain.ProposeFeePolicyParams {
	p.RequestKey = uuid.NewString()
	return p
}

// The approval fixes the cap and the maximum payer debit: OUR and SHA add the cap to the payer's debit, BEN deducts it
// from the principal and reserves nothing more, a certified zero-fee route has none.
func TestR5_ApprovalFixesTheFeeBasis(t *testing.T) {
	f := newR5(t)
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "SHA", "CAPPED", "1.25"))
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "BEN", "CAPPED", "4"))
	for bearer, want := range map[string][3]domain.Decimal{ // max fee, additional payer debit, max payer debit
		"OUR": {"2.5", "2.5", "102.5"}, "SHA": {"1.25", "1.25", "101.25"}, "BEN": {"4", "0", "100"},
	} {
		got, err := f.approve(f.create(t, "c-"+bearer, bearer, "100").TransferID)
		if err != nil || got.FeeMethod != domain.FeeMethodCapped || got.FeePolicyID == "" || got.ChargeBearer != bearer ||
			got.MaxFee != want[0] || got.AdditionalPayerDebit != want[1] || got.MaxPayerDebit != want[2] {
			t.Fatalf("%s: %+v %v, want %v", bearer, got, err, want)
		}
		if again, _ := testStore.GetTreasuryTransfer(f.ctx, f.tenantID, got.TransferID); again.MaxPayerDebit != want[2] {
			t.Fatalf("%s: read back %s", bearer, again.MaxPayerDebit)
		}
	}
	// A certified zero-fee route has no fee at all.
	f2 := newR5(t)
	r5Activate(t, f2.ctx, r5Params(f2.tenantID, f2.entity, f2.bank, "OUR", "CERTIFIED_ZERO", "0"))
	got, err := f2.approve(f2.create(t, "c-zero", "OUR", "100").TransferID)
	if err != nil || got.FeeMethod != domain.FeeMethodCertifiedZero || got.MaxFee != "0" || got.AdditionalPayerDebit != "0" || got.MaxPayerDebit != "100" {
		t.Fatalf("zero-fee: %+v %v", got, err)
	}
	// Binding: the hash covers the bearer, so a changed bearer on the row is a change the approval never saw.
	// A hash that never covered a bearer (v4) does not verify a row that has one.
	v4 := *got
	v4.ChargeBearer = "OUR"
	v4.TransferType = domain.TransferTypeSweep
	v4.ProtectedFieldHash = store.TransferSubjectHashForTest(got.Amount, got.CurrencyCode, got.SourceBankAccountID, got.TargetBankAccountID, got.ValueDate, got.Purpose, domain.TransferTypeSweep, "")
	if err := testStore.VerifyTransferSubject(&v4); !errors.Is(err, domain.ErrTransferHashMismatch) {
		t.Fatalf("a v4 hash verified a row with a bearer: %v", err)
	}
	tampered := *got
	tampered.ChargeBearer = "BEN"
	if err := testStore.VerifyTransferSubject(&tampered); !errors.Is(err, domain.ErrTransferHashMismatch) {
		t.Fatalf("a changed bearer verified: %v", err)
	}
}

// No bounded fee, no approval (Q6): no bearer, no policy, another bank, the wrong band, an expired window and an
// ambiguous scope all block.
func TestR5_AnUnboundedFeeBlocksApproval(t *testing.T) {
	f := newR5(t)
	if _, err := f.approve(f.create(t, "c-nobearer", "", "100").TransferID); !errors.Is(err, domain.ErrChargeBearerRequired) {
		t.Fatalf("no bearer: %v", err)
	}
	if _, err := f.approve(f.create(t, "c-nopolicy", "OUR", "100").TransferID); !errors.Is(err, domain.ErrFeePolicyMissing) {
		t.Fatalf("no policy: %v", err)
	}
	other := r5Params(f.tenantID, f.entity, "SOME-OTHER-BANK", "OUR", "CAPPED", "2")
	r5Activate(t, f.ctx, other)
	if _, err := f.approve(f.create(t, "c-otherbank", "OUR", "100").TransferID); !errors.Is(err, domain.ErrFeePolicyMissing) {
		t.Fatalf("another bank's policy: %v", err)
	}
	band := r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2")
	band.AmountMin, band.AmountMax = "1000", "5000"
	r5Activate(t, f.ctx, band)
	if _, err := f.approve(f.create(t, "c-band", "OUR", "100").TransferID); !errors.Is(err, domain.ErrFeePolicyMissing) {
		t.Fatalf("below the band: %v", err)
	}
	// An expired window (written directly: a proposal for a past window is refused).
	rawActivePolicy(t, f, "k-exp", "2000-01-01", "2000-12-31")
	if _, err := f.approve(f.create(t, "c-expired", "OUR", "100").TransferID); !errors.Is(err, domain.ErrFeePolicyMissing) {
		t.Fatalf("expired: %v", err)
	}
	// Two active policies over the same scope (the overlap check bypassed) decide nothing.
	for _, k := range []string{"k-a", "k-b"} {
		rawActivePolicy(t, f, k, "2020-01-01", "2999-12-31")
	}
	if _, err := f.approve(f.create(t, "c-ambiguous", "OUR", "100").TransferID); !errors.Is(err, domain.ErrFeePolicyAmbiguous) {
		t.Fatalf("ambiguous: %v", err)
	}
	// A BEN transfer whose cap would leave the beneficiary nothing is refused.
	ben := r5Params(f.tenantID, f.entity, f.bank, "BEN", "CAPPED", "100")
	r5Activate(t, f.ctx, ben)
	if _, err := f.approve(f.create(t, "c-bencredit", "BEN", "100").TransferID); !errors.Is(err, domain.ErrFeeBeneficiaryCredit) {
		t.Fatalf("no beneficiary credit: %v", err)
	}
}

// The fee is reserved with the principal at approval, once, under the liquidity lock; a payer-borne fee that would
// overdraw is refused, a deducted one is not.
func TestR5_ThePayerBorneFeeIsReservedOnce(t *testing.T) {
	f := newR5(t)
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "BEN", "CAPPED", "2.5"))
	fundAccount(t, f.ctx, f.tenantID, f.src, "204", time.Now().UTC().Add(-30*time.Minute))
	first := f.create(t, "c-1", "OUR", "100")
	if _, err := f.approve(first.TransferID); err != nil {
		t.Fatalf("first: %v", err)
	}
	// 102.5 is reserved: the second needs 102.5 more (205 > 204), though 100 + 100 would fit.
	second := f.create(t, "c-2", "OUR", "100")
	if _, err := f.approve(second.TransferID); !errors.Is(err, domain.ErrInsufficientLiquidity) {
		t.Fatalf("second payer-borne: %v", err)
	}
	if got, _ := testStore.GetTreasuryTransfer(f.ctx, f.tenantID, second.TransferID); got.Status != domain.TransferPendingApproval || got.FeePolicyID != "" {
		t.Fatalf("a refused approval recorded a basis: %+v", got)
	}
	if _, err := testStore.RejectTreasuryTransfer(f.ctx, domain.RejectTreasuryTransferParams{TenantID: f.tenantID, TransferID: second.TransferID, CheckerPrincipalID: "checker-1", Reason: "no funds"}); err != nil {
		t.Fatal(err)
	}
	// A beneficiary-borne fee is deducted from the principal: nothing more is reserved, so 100 still fits.
	third := f.create(t, "c-3", "BEN", "100")
	if got, err := f.approve(third.TransferID); err != nil || got.AdditionalPayerDebit != "0" {
		t.Fatalf("deducted fee: %+v %v", got, err)
	}
	// The release-time check counts the same reservation, once: 102.5 (the first, principal and cap) + 100 fits 204 ...
	if err := testStore.CheckTransferLiquidity(f.ctx, f.tenantID, third.TransferID); err != nil {
		t.Fatalf("release check of the third: %v", err)
	}
	// ... and not 202, where the cap alone makes the difference.
	fundAccount(t, f.ctx, f.tenantID, f.src, "202", time.Now().UTC().Add(-10*time.Minute))
	if err := testStore.CheckTransferLiquidity(f.ctx, f.tenantID, third.TransferID); !errors.Is(err, domain.ErrInsufficientLiquidity) {
		t.Fatalf("release check of the third at 202: %v", err)
	}
	if err := testStore.CheckTransferLiquidity(f.ctx, f.tenantID, first.TransferID); !errors.Is(err, domain.ErrInsufficientLiquidity) {
		t.Fatalf("release check of the first at 202 (its own cap and the third's principal): %v", err)
	}
}

// Release resolves the policy again: revoked or expired, it is no longer valid.
func TestR5_ReleaseResolvesThePolicyAgain(t *testing.T) {
	f := newR5(t)
	pol := r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	now := time.Now()
	if ok, err := testStore.TransferFeePolicyValid(f.ctx, f.tenantID, pol.PolicyID, now); !ok || err != nil {
		t.Fatalf("valid: %v %v", ok, err)
	}
	if ok, _ := testStore.TransferFeePolicyValid(f.ctx, f.tenantID, pol.PolicyID, now.AddDate(2000, 0, 0)); ok {
		t.Fatal("valid after its window")
	}
	if ok, _ := testStore.TransferFeePolicyValid(f.ctx, f.tenantID, pol.PolicyID, now.AddDate(-30, 0, 0)); ok {
		t.Fatal("valid before its window")
	}
	if ok, _ := testStore.TransferFeePolicyValid(f.ctx, f.tenantID, "", now); ok {
		t.Fatal("no policy is valid")
	}
	if _, err := testStore.RevokeFeePolicy(f.ctx, domain.RevokeFeePolicyParams{TenantID: f.tenantID, PolicyID: pol.PolicyID, RevokedBy: "cfo-1", Reason: "r"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := testStore.TransferFeePolicyValid(f.ctx, f.tenantID, pol.PolicyID, now); ok {
		t.Fatal("a revoked policy is valid")
	}
}

// Raw SQL cannot bend the rules.
func TestR5_TheDatabaseHoldsTheRules(t *testing.T) {
	f := newR5(t)
	pol := r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	draft, _, _ := testStore.CreateTreasuryTransfer(f.ctx, domain.CreateTreasuryTransferParams{TransferType: domain.TransferTypeSweep, ChargeBearer: "OUR", ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: f.tenantID, SourceBankAccountID: f.src, TargetBankAccountID: f.tgt, Amount: "100", CurrencyCode: "USD", CorrelationID: "d", MakerPrincipalID: "maker-1", SaveAsDraft: true})
	pending := f.create(t, "p", "OUR", "100")
	enable := ""
	if err := testPool.QueryRow(context.Background(), `SELECT enablement_id::text FROM transfer_type_enablements WHERE tenant_id = $1`, f.tenantID).Scan(&enable); err != nil {
		t.Fatal(err)
	}
	approve := func(set string) string {
		return `UPDATE treasury_transfers SET status = 'APPROVED', checker_principal_id = 'c', source_type_enablement_id = '` + enable + `', approval_rail_profile_id = 'rp', approval_rail_profile_digest = 'rd', ` + set + ` WHERE transfer_id = '` + pending.TransferID + `'`
	}
	good := `fee_policy_id = '` + pol.PolicyID + `', fee_method = 'CAPPED', max_fee = 2.5, additional_payer_debit = 2.5, max_payer_debit = 102.5`
	bg := context.Background()
	pid := "'" + pol.PolicyID + "'"
	for name, tc := range map[string]struct{ q, want string }{
		"approve with no policy":         {approve(`fee_method = 'CAPPED'`), "no active fee policy covers"},
		"approve with a bigger cap":      {approve(`fee_policy_id = '` + pol.PolicyID + `', fee_method = 'CAPPED', max_fee = 9, additional_payer_debit = 9, max_payer_debit = 109`), "not the policy's cap"},
		"approve hiding the fee":         {approve(`fee_policy_id = '` + pol.PolicyID + `', fee_method = 'CAPPED', max_fee = 2.5, additional_payer_debit = 0, max_payer_debit = 100`), "not the policy's cap"},
		"approve with a wrong max debit": {approve(`fee_policy_id = '` + pol.PolicyID + `', fee_method = 'CAPPED', max_fee = 2.5, additional_payer_debit = 2.5, max_payer_debit = 100`), "not the policy's cap"},
		"approve with a zero method":     {approve(`fee_policy_id = '` + pol.PolicyID + `', fee_method = 'CERTIFIED_ZERO', max_fee = 2.5, additional_payer_debit = 2.5, max_payer_debit = 102.5`), "not the policy's cap"},
		"basis outside approval":         {`UPDATE treasury_transfers SET max_fee = 1 WHERE transfer_id = '` + pending.TransferID + `'`, "recorded only at its approval"},
		"basis on insert":                {`INSERT INTO treasury_transfers (tenant_id, source_bank_account_id, target_bank_account_id, amount, currency_code, protected_field_hash, maker_principal_id, max_fee) SELECT tenant_id, source_bank_account_id, target_bank_account_id, 1, 'USD', 'h', 'm', 1 FROM treasury_transfers WHERE transfer_id = '` + pending.TransferID + `'`, "recorded only at its approval"},
		"bearer changed after drafting":  {`UPDATE treasury_transfers SET charge_bearer = 'BEN' WHERE transfer_id = '` + pending.TransferID + `'`, "changes only in DRAFT"},
		"unknown bearer":                 {`UPDATE treasury_transfers SET charge_bearer = 'XXX' WHERE transfer_id = '` + draft.TransferID + `'`, "treasury_transfers_bearer_known"},
		"terms rewritten":                {`UPDATE transfer_fee_policies SET max_fee = 99 WHERE policy_id = ` + pid, "terms never change"},
		"delete":                         {`DELETE FROM transfer_fee_policies WHERE policy_id = ` + pid, "never deleted"},
		"reactivate":                     {`UPDATE transfer_fee_policies SET status = 'PENDING_APPROVAL', decided_by = NULL, decided_at = NULL WHERE policy_id = ` + pid, "cannot go from ACTIVE to PENDING_APPROVAL"},
		"decision rewritten":             {`UPDATE transfer_fee_policies SET status = 'REVOKED', revoked_at = now(), revoked_by = 'x', revoke_reason = 'r', decided_by = 'someone-else' WHERE policy_id = ` + pid, "decision never changes"},
		"start active":                   {`INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max, charge_bearer, fee_method, max_fee, effective_from, effective_to, evidence_ref, contract_ref, reason, request_key, proposed_by, status, decided_by, decided_at) VALUES ('` + f.tenantID + `', 'e', 'b', 'USD', 'USD', 0, 1, 'OUR', 'CAPPED', 1, '2020-01-01', '2999-01-01', 'e', 'c', 'r', 'k1', 'p', 'ACTIVE', 'q', now())`, "starts PENDING_APPROVAL"},
		"capped at zero":                 {`INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max, charge_bearer, fee_method, max_fee, effective_from, effective_to, evidence_ref, contract_ref, reason, request_key, proposed_by) VALUES ('` + f.tenantID + `', 'e', 'b', 'USD', 'USD', 0, 1, 'OUR', 'CAPPED', 0, '2020-01-01', '2999-01-01', 'e', 'c', 'r', 'k2', 'p')`, "fee_policy_cap"},
		"zero route naming nothing":      {`INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max, charge_bearer, fee_method, max_fee, effective_from, effective_to, evidence_ref, contract_ref, reason, request_key, proposed_by) VALUES ('` + f.tenantID + `', 'e', 'b', 'USD', 'USD', 0, 1, 'OUR', 'CERTIFIED_ZERO', 0, '2020-01-01', '2999-01-01', 'e', 'c', 'r', 'k3', 'p')`, "fee_policy_zero_names_types"},
		"fee in another currency":        {`INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max, charge_bearer, fee_method, max_fee, effective_from, effective_to, evidence_ref, contract_ref, reason, request_key, proposed_by) VALUES ('` + f.tenantID + `', 'e', 'b', 'USD', 'EUR', 0, 1, 'OUR', 'CAPPED', 1, '2020-01-01', '2999-01-01', 'e', 'c', 'r', 'k4', 'p')`, "fee_policy_fee_currency"},
		"no expiry order":                {`INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max, charge_bearer, fee_method, max_fee, effective_from, effective_to, evidence_ref, contract_ref, reason, request_key, proposed_by) VALUES ('` + f.tenantID + `', 'e', 'b', 'USD', 'USD', 0, 1, 'OUR', 'CAPPED', 1, '2999-01-01', '2020-01-01', 'e', 'c', 'r', 'k5', 'p')`, "fee_policy_window"},
	} {
		if _, err := testPool.Exec(bg, tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	// A policy cannot be decided by its proposer, even written directly.
	if _, err := testPool.Exec(bg, `INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max, charge_bearer, fee_method, max_fee, effective_from, effective_to, evidence_ref, contract_ref, reason, request_key, proposed_by) VALUES ('`+f.tenantID+`', 'e', 'b', 'USD', 'USD', 0, 1, 'SHA', 'CAPPED', 1, '2020-01-01', '2999-01-01', 'e', 'c', 'r', 'k-self', 'p')`); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(bg, `UPDATE transfer_fee_policies SET status = 'ACTIVE', decided_by = 'p', decided_at = now() WHERE request_key = 'k-self'`); err == nil || !strings.Contains(err.Error(), "fee_policy_independent") {
		t.Fatalf("self decision: %v", err)
	}
	// The valid raw approval is accepted: the refusals above are the rules.
	if _, err := testPool.Exec(bg, approve(good)); err != nil {
		t.Fatalf("valid approval (control): %v", err)
	}
	if _, err := testPool.Exec(bg, `UPDATE treasury_transfers SET max_payer_debit = 1 WHERE transfer_id = '`+pending.TransferID+`'`); err == nil || !strings.Contains(err.Error(), "recorded only at its approval") {
		t.Fatalf("basis changed after approval: %v", err)
	}
}

// As the application role, another tenant reads no policy.
func TestR5_TheRegisterIsTenantScoped(t *testing.T) {
	f := newR5(t)
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	bg := context.Background()
	for _, stmt := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr04_app') THEN
			CREATE ROLE tr04_app LOGIN PASSWORD 'tr04' NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`GRANT USAGE ON SCHEMA public TO tr04_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tr04_app`,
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
	app := store.New(appPool, zap.NewNop())
	other := uuid.NewString()
	if list, err := app.ListFeePolicies(svcmiddleware.WithTenant(bg, other), other, f.entity); err != nil || len(list) != 0 {
		t.Fatalf("other tenant: %+v %v", list, err)
	}
	if list, err := app.ListFeePolicies(f.ctx, f.tenantID, f.entity); err != nil || len(list) != 1 {
		t.Fatalf("own tenant (control): %+v %v", list, err)
	}
	var n int
	if err := appPool.QueryRow(bg, `SELECT count(*) FROM transfer_fee_policies`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("an unscoped read saw %d (%v)", n, err)
	}
}

// Down is refused once a policy or a fee basis is recorded; without one, down and up apply.
func TestR5_MigrationDownAndUp(t *testing.T) {
	f := newR5(t)
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	read := func(n string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + n)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000034_transfer_fees.down.sql"), read("000034_transfer_fees.up.sql")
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
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000034 down refused") {
		t.Fatalf("down with a policy: %v", err)
	}
	if err := run(`SET LOCAL session_replication_role = replica`, `UPDATE treasury_transfers SET charge_bearer = NULL, fee_policy_id = NULL`, `DELETE FROM transfer_fee_policies`, down, up); err != nil {
		t.Fatalf("down/up: %v", err)
	}
}

// rawActivePolicy writes an ACTIVE policy for the fixture's scope directly (the register's overlap check and the
// proposal's window check are bypassed), through the legal pending-then-active steps.
func rawActivePolicy(t *testing.T, f *r5Fixture, key, from, to string) {
	t.Helper()
	bg := context.Background()
	if _, err := testPool.Exec(bg, `INSERT INTO transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, fee_currency, amount_min, amount_max,
		charge_bearer, fee_method, max_fee, effective_from, effective_to, evidence_ref, contract_ref, reason, request_key, proposed_by)
		VALUES ($1, $2, $3, 'USD', 'USD', 0, 1000000, 'OUR', 'CAPPED', 2, $5::date, $6::date, 'e', 'c', 'r', $4, 'p')`, f.tenantID, f.entity, f.bank, key, from, to); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(bg, `UPDATE transfer_fee_policies SET status = 'ACTIVE', decided_by = 'q', decided_at = now() WHERE tenant_id = $1 AND request_key = $2`, f.tenantID, key); err != nil {
		t.Fatal(err)
	}
}
