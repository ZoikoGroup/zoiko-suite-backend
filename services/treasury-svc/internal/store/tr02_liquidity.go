package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-02 (A27). BNK-09: "Insufficient/uncertain liquidity … blocks
// completion." The decision is made here, inside the transaction that puts
// the transfer's amount in flight, not in the handler on a balance read in
// an earlier transaction, so that two transfers from one account cannot
// both pass on the same cash.
//
// A transfer's amount is "in flight" — reserved against the source
// account's available balance — from the moment it awaits approval until
// the bank statement that shows it arrives:
//
//   - PENDING_APPROVAL, APPROVED, AUTHORIZED: not yet sent, but committed
//     to unless rejected or cancelled.
//   - SUBMITTED, LEDGER_POSTED, INTERCOMPANY_PAIRED: sent to the bank.
//   - COMPLETED after the latest balance's as-of time: the balance on file
//     cannot show it yet.
//
// DRAFT, REJECTED, CANCELLED and RETURNED reserve nothing. Counting a
// completed transfer the statement already shows (a statement is dated at
// midnight of its statement date) is deliberate: it over-reserves for at
// most a day, and an over-reservation refuses a transfer, never overdraws
// an account.
const liquidityReservingStatuses = `'PENDING_APPROVAL','APPROVED','AUTHORIZED','SUBMITTED','LEDGER_POSTED','INTERCOMPANY_PAIRED'`

// lockSourceAccountLiquidity serialises every liquidity decision on one
// source account for the rest of the caller's transaction. The key is
// tenant-qualified: account ids are UUIDs, but nothing else here relies on
// that.
func lockSourceAccountLiquidity(ctx context.Context, tx pgx.Tx, tenantID, sourceAccountID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		"treasury-liquidity:"+tenantID+":"+sourceAccountID)
	return err
}

// checkTransferLiquidity refuses a transfer the source account cannot
// cover. The caller must already hold lockSourceAccountLiquidity for the
// account. excludeTransferID is the transfer being decided when it already
// has a row (submit, resubmit, execute); "" when it has none yet (create).
//
// Refusals, in the order they are checked:
//   - ErrLiquidityUncertain: the account is not this tenant's, the
//     transfer is not in the account's currency (there is no FX leg), or
//     no balance is on file for the account.
//   - ErrLiquidityUncertain (ZS-TR-CTO-001 T7): the latest balance is
//     dated after now. It is not eligible, and an older balance is not
//     used in its place.
//   - ErrCashSourceStale (TR-03): the latest balance is
//     domain.BankBalanceStalenessThreshold old or older, measured against
//     the database clock at the moment of the check.
//   - ErrRestrictionsUnknown (TR-09, directive T12): no approved
//     restriction attestation is in force for the account, so what of its
//     cash is restricted is not known. The account is ineligible.
//   - ErrInsufficientLiquidity: available < reserved + restricted + amount,
//     where restricted is the account's governed restrictions in force
//     today that the bank does not already exclude (see
//     accountsRestrictions).
//   - ErrMinimumBalanceBreach: what would remain is below the legal
//     entity's configured minimum for the currency.
func checkTransferLiquidity(ctx context.Context, tx pgx.Tx, tenantID, sourceAccountID, currencyCode string, amount domain.Decimal, excludeTransferID string) error {
	// ZS-FIN-CTO-003 Q7: a transfer already approved reserves what its fee may debit beyond the principal, once.
	extraFee := domain.Decimal("0")
	if excludeTransferID != "" {
		var f string
		err := tx.QueryRow(ctx, `SELECT additional_payer_debit::text FROM treasury_transfers WHERE tenant_id = $1 AND transfer_id::text = $2`, tenantID, excludeTransferID).Scan(&f)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			extraFee = domain.Decimal(f)
		}
	}
	return checkTransferLiquidityWithFee(ctx, tx, tenantID, sourceAccountID, currencyCode, amount, extraFee, excludeTransferID)
}

// checkTransferLiquidityWithFee is checkTransferLiquidity for a transfer whose payer-borne fee, up to extraFee beyond
// the principal, is reserved with it (ZS-FIN-CTO-003 Q7).
func checkTransferLiquidityWithFee(ctx context.Context, tx pgx.Tx, tenantID, sourceAccountID, currencyCode string, amount, extraFee domain.Decimal, excludeTransferID string) error {
	var legalEntityID, accountCurrency string
	err := tx.QueryRow(ctx, `
		SELECT legal_entity_id, currency_code FROM bank_accounts
		WHERE tenant_id = $1 AND bank_account_id = $2`,
		tenantID, sourceAccountID).Scan(&legalEntityID, &accountCurrency)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: the source account is not on file", domain.ErrLiquidityUncertain)
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(accountCurrency), strings.TrimSpace(currencyCode)) {
		return fmt.Errorf("%w: the transfer is in %q but the source account holds %q", domain.ErrLiquidityUncertain, currencyCode, accountCurrency)
	}

	var available domain.Decimal
	var asOf, now time.Time
	err = tx.QueryRow(ctx, `
		SELECT available_balance::text, as_of_timestamp, clock_timestamp() FROM cash_balances
		WHERE tenant_id = $1 AND bank_account_id = $2
		ORDER BY as_of_timestamp DESC, created_at DESC, balance_id DESC
		LIMIT 1`,
		tenantID, sourceAccountID).Scan(&available, &asOf, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: no balance is on file for the source account", domain.ErrLiquidityUncertain)
	}
	if err != nil {
		return err
	}
	// TR-03 (A17). ZS-SVC-E-001 BNK-08: a stale source "may block treasury
	// decisions by policy; never silently carry forward old bank balance as
	// current". ZS-SVC-SPEC-001 SVC-NEG-14: a "critical command never relies
	// on stale projection as authority". A transfer is decided on a balance
	// no older than the threshold BNK-08 already uses for positions, so the
	// service has one definition of stale. The threshold's value awaits
	// Treasury/CFO/SRE approval (ZS-SVC-E-001 §16); see
	// docs/architecture/treasury-open-decisions.md T1.
	//
	// ZS-TR-CTO-001 (the CTO's recommendation, owner ratification pending)
	// adds: a future-dated balance is never eligible and is not replaced
	// by an older one (T7), equality at expiry blocks (T1), and "now" is
	// the clock when the check runs — clock_timestamp(), not the frozen
	// transaction start — because the check can wait on the account's
	// liquidity lock (see domain.BalanceEligibleForCommitment).
	if err := domain.BalanceEligibleForCommitment(asOf, now); err != nil {
		return err
	}

	restrictions, err := accountsRestrictions(ctx, tx, tenantID, []string{sourceAccountID}, now)
	if err != nil {
		return err
	}
	if len(restrictions.UnknownAccounts) > 0 {
		return domain.ErrRestrictionsUnknown
	}

	var reserved domain.Decimal
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount + additional_payer_debit), 0)::text FROM treasury_transfers
		WHERE tenant_id = $1 AND source_bank_account_id = $2
		  AND transfer_id::text <> $3
		  AND upper(currency_code) = upper($4)
		  AND (status IN (`+liquidityReservingStatuses+`)
		       OR (status = 'COMPLETED' AND updated_at > $5))`,
		tenantID, sourceAccountID, excludeTransferID, accountCurrency, asOf).Scan(&reserved); err != nil {
		return err
	}

	var minimum domain.Decimal = "0"
	err = tx.QueryRow(ctx, `
		SELECT minimum_required_balance::text FROM liquidity_thresholds
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND upper(currency_code) = upper($3)
		ORDER BY created_at DESC
		LIMIT 1`,
		tenantID, legalEntityID, accountCurrency).Scan(&minimum)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	remaining, err := domain.NetDecimals(available, reserved, restrictions.RestrictedAmount, amount, extraFee)
	if err != nil {
		return err
	}
	if cmp, err := remaining.Cmp("0"); err != nil {
		return err
	} else if cmp < 0 {
		return fmt.Errorf("%w: available %s, in flight %s, restricted %s, this transfer %s",
			domain.ErrInsufficientLiquidity, available.MoneyText(), reserved.MoneyText(),
			restrictions.RestrictedAmount.MoneyText(), amount.MoneyText())
	}
	if cmp, err := remaining.Cmp(minimum); err != nil {
		return err
	} else if cmp < 0 {
		return fmt.Errorf("%w: %s would remain, the minimum is %s",
			domain.ErrMinimumBalanceBreach, remaining.MoneyText(), minimum.MoneyText())
	}
	return nil
}

// CheckTransferLiquidity re-decides an existing transfer's liquidity just
// before it is sent to the bank: the balance on file, or the account's
// other transfers, may have changed since it was approved. The transfer's
// own amount is counted once — it is excluded from the in-flight sum.
func (s *PgStore) CheckTransferLiquidity(ctx context.Context, tenantID, transferID string) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var t domain.TreasuryTransfer
		if err := scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers WHERE transfer_id=$1 AND tenant_id=$2`, transferID, tenantID), &t); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrTransferNotFound
			}
			return err
		}
		if err := lockSourceAccountLiquidity(ctx, tx, tenantID, t.SourceBankAccountID); err != nil {
			return err
		}
		return checkTransferLiquidity(ctx, tx, tenantID, t.SourceBankAccountID, t.CurrencyCode, t.Amount, t.TransferID)
	})
}
