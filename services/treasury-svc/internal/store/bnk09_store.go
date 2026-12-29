// BNK-09 Treasury Transfer persistence — see migration
// 000004_add_bnk09_treasury_transfer for the schema this operates on.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/treasury-svc/internal/domain"
)

// protectedHashV2Prefix marks a hash computed from exact decimal text. It
// fits inside the existing VARCHAR(64) protected_field_hash column, so the
// compatibility split needs no schema migration: pre-A34 rows are 64
// lowercase hex characters, new rows are "v2:" plus a 43-character base64url
// SHA-256. Hex cannot contain 'v' or ':', so the two formats are unambiguous.
const protectedHashV2Prefix = "v2:"

// protectedHashV3Prefix (TR-15) marks a hash that also binds the value date
// and purpose (ZS-SVC-E-001 §2 invariant 21). "v3:" plus 43 characters still
// fits VARCHAR(64).
const protectedHashV3Prefix = "v3:"

// protectedHashV4Prefix (ZS-FIN-CTO-003 Q1) marks a hash that also covers the transfer type.
const protectedHashV4Prefix = "v4:"

// protectedHashV5Prefix (ZS-FIN-CTO-003 Q7) marks a hash that also covers the charge bearer.
const protectedHashV5Prefix = "v5:"

const treasuryTransferColumns = `
	transfer_id, tenant_id, source_bank_account_id, target_bank_account_id, amount::text, currency_code, correlation_id, is_cross_entity,
	protected_field_hash, status, maker_principal_id, checker_principal_id, authorizer_principal_id, reject_reason, payment_attempt_id, source_journal_id, intercompany_entry_id,
	cancel_reason, return_reason, resolution_note,
	settled_at, settlement_payment_id, settlement_finality_source,
	CASE WHEN accounting_basis IS NOT NULL THEN accounting_basis WHEN source_journal_id <> '' THEN 'SUBMISSION' ELSE '' END,
	payment_generation, return_source, prior_payment_open,
	COALESCE(to_char(value_date, 'YYYY-MM-DD'), ''), purpose,
	COALESCE(transfer_type, ''), COALESCE(source_type_enablement_id::text, ''), COALESCE(target_type_enablement_id::text, ''),
	COALESCE(submitted_by_principal_id, ''),
	COALESCE(charge_bearer, ''), COALESCE(fee_policy_id::text, ''), COALESCE(fee_method, ''),
	max_fee::text, additional_payer_debit::text, max_payer_debit::text,
	COALESCE(approval_rail_profile_id, ''), COALESCE(approval_rail_profile_digest, ''),
	COALESCE(dispatch_rail_profile_id, ''), COALESCE(dispatch_rail_profile_digest, ''),
	created_at, updated_at`

func scanTreasuryTransfer(row pgx.Row, t *domain.TreasuryTransfer) error {
	var maxFee, payerDebit, maxDebit *string
	err := scanTreasuryTransferRaw(row, t, &maxFee, &payerDebit, &maxDebit)
	if err != nil {
		return err
	}
	if t.MaxFee, err = nullableDecimal(maxFee); err != nil {
		return err
	}
	if t.AdditionalPayerDebit, err = nullableDecimal(payerDebit); err != nil {
		return err
	}
	if t.AdditionalPayerDebit == "" {
		t.AdditionalPayerDebit = "0"
	}
	t.MaxPayerDebit, err = nullableDecimal(maxDebit)
	return err
}

func scanTreasuryTransferRaw(row pgx.Row, t *domain.TreasuryTransfer, maxFee, payerDebit, maxDebit **string) error {
	return row.Scan(&t.TransferID, &t.TenantID, &t.SourceBankAccountID, &t.TargetBankAccountID, &t.Amount, &t.CurrencyCode, &t.CorrelationID, &t.IsCrossEntity,
		&t.ProtectedFieldHash, &t.Status, &t.MakerPrincipalID, &t.CheckerPrincipalID, &t.AuthorizerPrincipalID, &t.RejectReason, &t.PaymentAttemptID, &t.SourceJournalID, &t.IntercompanyEntryID,
		&t.CancelReason, &t.ReturnReason, &t.ResolutionNote,
		&t.SettledAt, &t.SettlementPaymentID, &t.SettlementFinalitySource,
		&t.AccountingBasis,
		&t.PaymentGeneration, &t.ReturnSource, &t.PriorPaymentOpen,
		&t.ValueDate, &t.Purpose,
		&t.TransferType, &t.SourceTypeEnablementID, &t.TargetTypeEnablementID,
		&t.SubmittedByPrincipalID,
		&t.ChargeBearer, &t.FeePolicyID, &t.FeeMethod, maxFee, payerDebit, maxDebit,
		&t.ApprovalRailProfileID, &t.ApprovalRailProfileDigest, &t.DispatchRailProfileID, &t.DispatchRailProfileDigest,
		&t.CreatedAt, &t.UpdatedAt)
}

// transferSubjectHash (TR-15, A26) is the protected-field hash of every
// transfer written from TR-15 on: the v2 fields plus the value date and the
// purpose, which ZS-SVC-E-001 §2 invariant 21 binds into the authorization.
// The purpose is hashed last: it is free text and may contain the
// separator, while every field before it cannot (exact decimal, currency
// code, account UUIDs, a YYYY-MM-DD date), so no two subjects share a
// pre-image.
func transferSubjectHash(amount domain.Decimal, currencyCode, srcAcctID, tgtAcctID, valueDate, purpose, transferType, chargeBearer string) string {
	if chargeBearer != "" {
		// ZS-FIN-CTO-003 Q7: the charge bearer binds the approval too (v5). The fixed codes come before the free text.
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s", amount.MoneyText(), currencyCode, srcAcctID, tgtAcctID, valueDate, transferType, chargeBearer, purpose)))
		return protectedHashV5Prefix + base64.RawURLEncoding.EncodeToString(sum[:])
	}
	if transferType != "" {
		// ZS-FIN-CTO-003 Q1: the type binds the approval too (v4). The type is a fixed code, hashed before the free-text
		// purpose so no two subjects share a pre-image.
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s", amount.MoneyText(), currencyCode, srcAcctID, tgtAcctID, valueDate, transferType, purpose)))
		return protectedHashV4Prefix + base64.RawURLEncoding.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%s|%s", amount.MoneyText(), currencyCode, srcAcctID, tgtAcctID, valueDate, purpose)))
	return protectedHashV3Prefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

// transferSubjectHashMatches checks a transfer's protected fields against
// its stored hash. A v3 hash must match exactly. A hash written before
// TR-15 never covered a value date or purpose, so it verifies only while
// the row still has neither: one appearing on such a row is a change the
// approval never saw.
func transferSubjectHashMatches(t *domain.TreasuryTransfer) bool {
	if strings.HasPrefix(t.ProtectedFieldHash, protectedHashV5Prefix) {
		return t.ChargeBearer != "" && transferSubjectHash(t.Amount, t.CurrencyCode, t.SourceBankAccountID, t.TargetBankAccountID, t.ValueDate, t.Purpose, t.TransferType, t.ChargeBearer) == t.ProtectedFieldHash
	}
	if strings.HasPrefix(t.ProtectedFieldHash, protectedHashV4Prefix) {
		// A v4 hash never covered a charge bearer: one appearing on the row is a change the approval never saw.
		return t.TransferType != "" && t.ChargeBearer == "" && transferSubjectHash(t.Amount, t.CurrencyCode, t.SourceBankAccountID, t.TargetBankAccountID, t.ValueDate, t.Purpose, t.TransferType, "") == t.ProtectedFieldHash
	}
	if strings.HasPrefix(t.ProtectedFieldHash, protectedHashV3Prefix) {
		// A v3 hash never covered a type: one appearing on the row is a change the approval never saw.
		return t.TransferType == "" && t.ChargeBearer == "" && transferSubjectHash(t.Amount, t.CurrencyCode, t.SourceBankAccountID, t.TargetBankAccountID, t.ValueDate, t.Purpose, "", "") == t.ProtectedFieldHash
	}
	if t.ValueDate != "" || t.Purpose != "" || t.TransferType != "" || t.ChargeBearer != "" {
		return false
	}
	return protectedFieldHashMatches(t.Amount, t.CurrencyCode, t.SourceBankAccountID, t.TargetBankAccountID, t.ProtectedFieldHash)
}

// protectedFieldHash hashes the fields a treasury transfer's approval must
// stay honest about — recomputed at ApproveTreasuryTransfer time and
// compared against the value captured at creation.
//
// New rows hash the exact Decimal at the column's fixed four-place scale,
// never through float64, and prefix the digest with protectedHashV2Prefix.
// Older rows were hashed with fmt.Sprintf("%.4f", float64) and stored as
// bare hex. Those are not byte-identical to exact decimal formatting for
// every NUMERIC(20,4) value: above roughly 2^39 units the nearest float64 can
// be far enough from the stored decimal that %.4f crosses a 0.0001 boundary
// (for example 596267352650.6170 formats through float64 as
// "596267352650.6169"). The version marker lets
// protectedFieldHashMatches accept the legacy rendering only for old rows,
// without also accepting a legacy rendering of a new row's exact hash. The
// float64 parse is confined to that old-row comparison; it is never used to
// compute a new hash or money.
func protectedFieldHash(amount domain.Decimal, currencyCode, srcAcctID, tgtAcctID string) string {
	sum := protectedFieldDigest(amount.MoneyText(), currencyCode, srcAcctID, tgtAcctID)
	return protectedHashV2Prefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

// legacyProtectedFieldHash reproduces the pre-A34 hash for an amount read
// back from NUMERIC(20,4). It is verification-only compatibility, not a
// money calculation: the exact decimal is parsed to the same float64 the old
// code scanned and formatted with the same %.4f verb. An unparseable value
// returns "", which can never equal a stored digest.
func legacyProtectedFieldHash(amount domain.Decimal, currencyCode, srcAcctID, tgtAcctID string) string {
	f, err := strconv.ParseFloat(amount.MoneyText(), 64)
	if err != nil {
		return ""
	}
	return hashProtectedFields(fmt.Sprintf("%.4f", f), currencyCode, srcAcctID, tgtAcctID)
}

// hashProtectedFields is the pre-A34 64-character hex rendering, retained so
// an exact-hash row written by an intermediate build (before the version
// marker) and a legacy float-formatted row can both still verify.
func hashProtectedFields(amountText, currencyCode, srcAcctID, tgtAcctID string) string {
	sum := protectedFieldDigest(amountText, currencyCode, srcAcctID, tgtAcctID)
	return hex.EncodeToString(sum[:])
}

func protectedFieldDigest(amountText, currencyCode, srcAcctID, tgtAcctID string) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s", amountText, currencyCode, srcAcctID, tgtAcctID)))
}

// protectedFieldHashMatches accepts the exact versioned hash written by this
// pass and, for rows written before it, either the exact unversioned hash or
// the legacy float-formatted hash. A v2 hash is never checked against the
// legacy rendering: at large magnitudes float64 can map two adjacent
// four-decimal amounts to the same legacy text, and a new row must not accept
// that ambiguity. A row is invalid only when no format valid for its stored
// version matches, so tampering still fails closed.
func protectedFieldHashMatches(amount domain.Decimal, currencyCode, srcAcctID, tgtAcctID, stored string) bool {
	if stored == "" {
		return false
	}
	if strings.HasPrefix(stored, protectedHashV2Prefix) {
		return protectedFieldHash(amount, currencyCode, srcAcctID, tgtAcctID) == stored
	}
	return hashProtectedFields(amount.MoneyText(), currencyCode, srcAcctID, tgtAcctID) == stored ||
		legacyProtectedFieldHash(amount, currencyCode, srcAcctID, tgtAcctID) == stored
}

// VerifyTransferSubject (TR-15) is the execute-time re-check of the
// protected-field hash ApproveTreasuryTransfer checked: the subject sent to
// BNK-06 must still be the one that was approved.
func (s *PgStore) VerifyTransferSubject(t *domain.TreasuryTransfer) error {
	if !transferSubjectHashMatches(t) {
		return domain.ErrTransferHashMismatch
	}
	return nil
}

// CreateTreasuryTransfer is BNK-09's maker entry point. Idempotent on
// (tenant_id, correlation_id): a retried create returns the original
// transfer rather than creating a second one.
//
// TR-02: a transfer created for approval puts its amount in flight, so the
// source account's liquidity is decided here, under the account's
// liquidity lock (see checkTransferLiquidity). A retry is answered before
// the check: the original already holds its reservation, and counting it
// twice would refuse the retry of a transfer that was accepted. A draft
// reserves nothing and is not checked until it is submitted.
func (s *PgStore) CreateTreasuryTransfer(ctx context.Context, p domain.CreateTreasuryTransferParams) (*domain.TreasuryTransfer, bool, error) {
	created := false
	var t domain.TreasuryTransfer
	hash := transferSubjectHash(p.Amount, p.CurrencyCode, p.SourceBankAccountID, p.TargetBankAccountID, p.ValueDate, p.Purpose, p.TransferType, p.ChargeBearer)
	initialStatus := domain.TransferPendingApproval
	if p.SaveAsDraft {
		initialStatus = domain.TransferDraft
	}
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		if !p.SaveAsDraft {
			if err := lockSourceAccountLiquidity(ctx, tx, p.TenantID, p.SourceBankAccountID); err != nil {
				return err
			}
			if p.CorrelationID != "" {
				err := scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers WHERE tenant_id=$1 AND correlation_id=$2`, p.TenantID, p.CorrelationID), &t)
				if err == nil {
					return nil
				}
				if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			if err := checkTransferLiquidity(ctx, tx, p.TenantID, p.SourceBankAccountID, p.CurrencyCode, p.Amount, ""); err != nil {
				return err
			}
		}
		row := tx.QueryRow(ctx, `
			INSERT INTO treasury_transfers (
				tenant_id, source_bank_account_id, target_bank_account_id, amount, currency_code, correlation_id, is_cross_entity,
				protected_field_hash, status, maker_principal_id, value_date, purpose, transfer_type, charge_bearer
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::date,$12,NULLIF($13, ''),NULLIF($14, ''))
			ON CONFLICT (tenant_id, correlation_id) WHERE correlation_id <> '' DO NOTHING
			RETURNING `+treasuryTransferColumns,
			p.TenantID, p.SourceBankAccountID, p.TargetBankAccountID, p.Amount, p.CurrencyCode, p.CorrelationID, p.IsCrossEntity,
			hash, initialStatus, p.MakerPrincipalID, p.ValueDate, p.Purpose, p.TransferType, p.ChargeBearer)
		err := scanTreasuryTransfer(row, &t)
		if err == nil {
			created = true
			// Enqueue treasury_transfer.created event
			return s.enqueueTreasuryTransferEvent(ctx, tx, "created", "treasury_transfer.created", &t, p.MakerPrincipalID, map[string]any{
				"transfer_id":       t.TransferID,
				"tenant_id":         t.TenantID,
				"source_account_id": t.SourceBankAccountID,
				"target_account_id": t.TargetBankAccountID,
				"amount":            t.Amount,
				"currency_code":     t.CurrencyCode,
				"is_cross_entity":   t.IsCrossEntity,
				"status":            t.Status,
				"value_date":        t.ValueDate,
				"purpose":           t.Purpose,
			})
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers WHERE tenant_id=$1 AND correlation_id=$2`, p.TenantID, p.CorrelationID), &t)
	})
	if err != nil {
		return nil, false, err
	}
	return &t, created, nil
}

func (s *PgStore) GetTreasuryTransfer(ctx context.Context, tenantID, transferID string) (*domain.TreasuryTransfer, error) {
	var t domain.TreasuryTransfer
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers WHERE transfer_id=$1 AND tenant_id=$2`, transferID, tenantID), &t)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrTransferNotFound
		}
		return nil, err
	}
	return &t, nil
}

func (s *PgStore) notFoundOrInvalidTransfer(ctx context.Context, tenantID, transferID string) error {
	if _, err := s.GetTreasuryTransfer(ctx, tenantID, transferID); err != nil {
		return err
	}
	return domain.ErrInvalidTransferTransition
}

// notFoundAwaitingSettlementOrInvalid explains a refused accounting step:
// the transfer is unknown, its payment is not settled yet (T8 containment),
// or it is not at that step.
func (s *PgStore) notFoundAwaitingSettlementOrInvalid(ctx context.Context, tenantID, transferID string) error {
	t, err := s.GetTreasuryTransfer(ctx, tenantID, transferID)
	if err != nil {
		return err
	}
	if domain.AwaitingSettlement(t) {
		return domain.ErrTransferAwaitingSettlement
	}
	return domain.ErrInvalidTransferTransition
}

// ApproveTreasuryTransfer is BNK-09's checker entry point. Enforces two
// real controls before the CAS update ever runs: the checker must differ
// from the maker (also backed by migration 000004's own trigger), and the
// transfer's protected fields must still hash to what they were at
// creation — a mismatch means something altered amount/currency/accounts
// between creation and approval, which must invalidate the approval
// rather than silently proceed.
func (s *PgStore) ApproveTreasuryTransfer(ctx context.Context, p domain.ApproveTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	existing, err := s.GetTreasuryTransfer(ctx, p.TenantID, p.TransferID)
	if err != nil {
		return nil, err
	}
	if existing.MakerPrincipalID == p.CheckerPrincipalID {
		return nil, domain.ErrTransferSelfApproval
	}
	if !transferSubjectHashMatches(existing) {
		return nil, domain.ErrTransferHashMismatch
	}
	// TR-15: approving a transfer whose value date has passed would approve
	// a payment that cannot be sent as approved (the execute step refuses
	// it too); the maker cancels it and raises a new one. TR-15b4c: passed
	// in every time zone; passed in the paying rail's own is the calendar's
	// refusal, made before this.
	at := p.At
	if at.IsZero() {
		at = time.Now()
	}
	if domain.ValueDatePassedEverywhere(existing.ValueDate, at) {
		return nil, domain.ErrValueDatePassed
	}

	// ZS-FIN-CTO-003 Q1/Q2: a typed transfer whose type fits its accounts and is enabled for its entities.
	// A transfer not pending approval is refused below as an invalid transition, whatever its type.
	pending := existing.Status == domain.TransferPendingApproval
	if pending {
		if err := domain.ValidateTransferTypeForAccounts(existing.TransferType, existing.IsCrossEntity); err != nil {
			return nil, err
		}
		// ZS-FIN-CTO-003 Q7: the charge bearer is chosen before approval.
		if existing.ChargeBearer == "" {
			return nil, domain.ErrChargeBearerRequired
		}
		// ZS-FIN-CTO-003 Q4 (TR-15b4b): approved only against the certified rail calendar the value date was checked on.
		if !p.Rail.Bound() {
			return nil, domain.ErrRailCalendarNotBound
		}
	}

	var t domain.TreasuryTransfer
	err = s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		var srcEnablement, tgtEnablement string
		var policy *domain.FeePolicy
		var basis domain.FeeBasis
		if pending {
			var err error
			if srcEnablement, tgtEnablement, err = lockTypeEnablementsForTransfer(ctx, tx, existing); err != nil {
				return err
			}
			// ZS-FIN-CTO-003 Q5-Q7: the fee is bounded by an active policy or certified zero-fee route, and what it may
			// debit beyond the principal is reserved with it, atomically, under the account's liquidity lock.
			if err := lockSourceAccountLiquidity(ctx, tx, p.TenantID, existing.SourceBankAccountID); err != nil {
				return err
			}
			if policy, err = resolveFeePolicy(ctx, tx, existing); err != nil {
				return err
			}
			if basis, err = domain.ComputeFeeBasis(existing.ChargeBearer, existing.Amount, policy.MaxFee); err != nil {
				return err
			}
			if err := checkTransferLiquidityWithFee(ctx, tx, p.TenantID, existing.SourceBankAccountID, existing.CurrencyCode, existing.Amount, basis.AdditionalPayerDebit, existing.TransferID); err != nil {
				return err
			}
		}
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, checker_principal_id=$4, source_type_enablement_id=NULLIF($5, '')::uuid,
			    target_type_enablement_id=NULLIF($6, '')::uuid, fee_policy_id=NULLIF($7, '')::uuid, fee_method=NULLIF($8, ''),
			    max_fee=NULLIF($9, '')::numeric, additional_payer_debit=COALESCE(NULLIF($10, '')::numeric, 0),
			    max_payer_debit=NULLIF($11, '')::numeric, approval_rail_profile_id=$12, approval_rail_profile_digest=$13, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status='PENDING_APPROVAL'
			RETURNING `+treasuryTransferColumns,
			p.TransferID, p.TenantID, domain.TransferApproved, p.CheckerPrincipalID, srcEnablement, tgtEnablement,
			feeArg(policy != nil, func() string { return policy.PolicyID }), feeArg(policy != nil, func() string { return policy.FeeMethod }),
			feeArg(policy != nil, func() string { return string(basis.MaxFee) }), feeArg(policy != nil, func() string { return string(basis.AdditionalPayerDebit) }),
			feeArg(policy != nil, func() string { return string(basis.MaxPayerDebit) }), p.Rail.ProfileID, p.Rail.ProfileDigest)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		// Enqueue treasury_transfer.approved event (1.1.0: the rail calendar this approval relied on, TR-15b4b)
		return s.enqueueTreasuryTransferEvent(ctx, tx, "approved", "treasury_transfer.approved", &t, p.CheckerPrincipalID, map[string]any{
			"transfer_id":       t.TransferID,
			"tenant_id":         t.TenantID,
			"status":            t.Status,
			"checker_principal": t.CheckerPrincipalID,
			"rail_calendar":     t.ApprovalRail(),
			"value_date":        t.ValueDate,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, p.TenantID, p.TransferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// AuthorizeTreasuryTransfer is the doc's own additional dual-control step
// for cross-entity transfers — mirrors ApproveTreasuryTransfer's shape
// exactly (self-check before the CAS update, DB trigger as the second
// line of defense). Only valid from APPROVED on a cross-entity transfer;
// same-entity transfers have no AUTHORIZED state to reach at all.
func (s *PgStore) AuthorizeTreasuryTransfer(ctx context.Context, p domain.AuthorizeTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	existing, err := s.GetTreasuryTransfer(ctx, p.TenantID, p.TransferID)
	if err != nil {
		return nil, err
	}
	if existing.MakerPrincipalID == p.AuthorizerPrincipalID {
		return nil, domain.ErrTransferSelfAuthorization
	}
	if !domain.CanAuthorizeTransfer(existing.Status, existing.IsCrossEntity) {
		return nil, domain.ErrInvalidTransferTransition
	}
	// T14 (ZS-FIN-CTO-002): three different people. The database refuses it
	// too (migration 000028), whatever writes the row.
	if existing.CheckerPrincipalID == p.AuthorizerPrincipalID {
		return nil, domain.ErrTransferAuthorizerIsApprover
	}

	var t domain.TreasuryTransfer
	err = s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, authorizer_principal_id=$4, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status='APPROVED' AND is_cross_entity=true
			RETURNING `+treasuryTransferColumns,
			p.TransferID, p.TenantID, domain.TransferAuthorized, p.AuthorizerPrincipalID)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		// Enqueue treasury_transfer.authorized event
		return s.enqueueTreasuryTransferEvent(ctx, tx, "authorized", "treasury_transfer.authorized", &t, p.AuthorizerPrincipalID, map[string]any{
			"transfer_id":          t.TransferID,
			"tenant_id":            t.TenantID,
			"status":               t.Status,
			"authorizer_principal": t.AuthorizerPrincipalID,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, p.TenantID, p.TransferID)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "sod_transfer_authorizer_not_approver" {
		return nil, domain.ErrTransferAuthorizerIsApprover
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ListTransfers is the doc's own ListTransfers query — tenant-scoped,
// with optional legal_entity_id/status filters. legal_entity_id is
// resolved via source_bank_account_id's owning account (treasury_transfers
// itself has no legal_entity_id column — the transfer's legal entity is
// always the source account's), matching how every other BNK-09 command
// already derives legal entity from the source account.
func (s *PgStore) ListTransfers(ctx context.Context, p domain.ListTransfersParams) ([]domain.TreasuryTransfer, error) {
	limit := p.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var results []domain.TreasuryTransfer
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		query := `
			SELECT ` + treasuryTransferColumns + ` FROM treasury_transfers t
			WHERE t.tenant_id=$1
				AND ($2='' OR EXISTS (SELECT 1 FROM bank_accounts ba WHERE ba.bank_account_id=t.source_bank_account_id AND ba.legal_entity_id=$2))
				AND ($3='' OR t.status=$3)
			ORDER BY t.created_at DESC
			LIMIT $4 OFFSET $5`
		rows, err := tx.Query(ctx, query, p.TenantID, p.LegalEntityID, p.Status, limit, p.Offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t domain.TreasuryTransfer
			if err := scanTreasuryTransfer(rows, &t); err != nil {
				return err
			}
			results = append(results, t)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if results == nil {
		results = []domain.TreasuryTransfer{}
	}
	return results, nil
}

func (s *PgStore) RejectTreasuryTransfer(ctx context.Context, p domain.RejectTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	existing, err := s.GetTreasuryTransfer(ctx, p.TenantID, p.TransferID)
	if err != nil {
		return nil, err
	}
	if existing.MakerPrincipalID == p.CheckerPrincipalID {
		return nil, domain.ErrTransferSelfApproval
	}
	var t domain.TreasuryTransfer
	err = s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, checker_principal_id=$4, reject_reason=$5, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status='PENDING_APPROVAL'
			RETURNING `+treasuryTransferColumns,
			p.TransferID, p.TenantID, domain.TransferRejected, p.CheckerPrincipalID, p.Reason)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		// Enqueue treasury_transfer.rejected event
		return s.enqueueTreasuryTransferEvent(ctx, tx, "rejected", "treasury_transfer.rejected", &t, p.CheckerPrincipalID, map[string]any{
			"transfer_id":       t.TransferID,
			"tenant_id":         t.TenantID,
			"status":            t.Status,
			"reject_reason":     t.RejectReason,
			"checker_principal": t.CheckerPrincipalID,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, p.TenantID, p.TransferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// MarkTransferSubmitted, MarkTransferLedgerPosted,
// MarkTransferIntercompanyPaired and CompleteSettledTransfer are the saga's
// individual step transitions, each a narrow CAS update driven by
// ExecuteTreasuryTransfer's resumable handler loop — see
// internal/handler/bnk09_handler.go.

// MarkTransferSubmitted records BNK-06 accepting the payment attempt. A
// same-entity transfer is submitted from APPROVED; a cross-entity one only
// from AUTHORIZED, the extra dual-control step ExecuteTreasuryTransfer
// requires first. The predecessor is tied to is_cross_entity here too, so
// the store cannot record a cross-entity submission that skipped
// authorization.
//
// TR-16: actorPrincipalID is the principal who executed the transfer; the
// payment attempt id is in the event's data, not its correlation id.
func (s *PgStore) MarkTransferSubmitted(ctx context.Context, tenantID, transferID, paymentAttemptID, actorPrincipalID string, rail domain.RailCalendarEvidence) (*domain.TreasuryTransfer, error) {
	// ZS-FIN-CTO-003 Q4 (TR-15b4b): released only against the certified rail calendar in force at release.
	if !rail.Bound() {
		return nil, domain.ErrRailCalendarNotBound
	}
	var t domain.TreasuryTransfer
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// ZS-FIN-CTO-003 Q3: the executor is none of the maker, approver or authorizer (rechecked under the row lock).
		var maker, checker, authorizer string
		if err := tx.QueryRow(ctx, `SELECT maker_principal_id, checker_principal_id, authorizer_principal_id FROM treasury_transfers
			WHERE transfer_id=$1 AND tenant_id=$2 FOR UPDATE`, transferID, tenantID).Scan(&maker, &checker, &authorizer); err != nil {
			return err
		}
		if !domain.ExecutorIndependent(&domain.TreasuryTransfer{MakerPrincipalID: maker, CheckerPrincipalID: checker, AuthorizerPrincipalID: authorizer}, actorPrincipalID) {
			return domain.ErrExecutorNotIndependent
		}
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, payment_attempt_id=$4, submitted_by_principal_id=$5,
			    dispatch_rail_profile_id=$6, dispatch_rail_profile_digest=$7, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2
				AND ((status='APPROVED' AND NOT is_cross_entity) OR (status='AUTHORIZED' AND is_cross_entity))
			RETURNING `+treasuryTransferColumns,
			transferID, tenantID, domain.TransferSubmitted, paymentAttemptID, actorPrincipalID, rail.ProfileID, rail.ProfileDigest)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		// Enqueue treasury_transfer.submitted event (1.1.0: the rail calendar in force at release, TR-15b4b)
		return s.enqueueTreasuryTransferEvent(ctx, tx, "submitted", "treasury_transfer.submitted", &t, actorPrincipalID, map[string]any{
			"transfer_id":        t.TransferID,
			"tenant_id":          t.TenantID,
			"status":             t.Status,
			"payment_attempt_id": t.PaymentAttemptID,
			"rail_calendar":      t.DispatchRail(),
			"value_date":         t.ValueDate,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, tenantID, transferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// MarkTransferLedgerPosted records general-ledger-svc's journal for a
// cross-entity transfer. TR-16 (A28): it emits treasury-transfer.ledger-posted
// with the journal id, in the same transaction, so the accounting
// consequence is part of the transfer's evidence (BNK-09 "accounting/
// intercompany events").
//
// T8 containment (ZS-FIN-CTO-002): only once BNK-07's settlement evidence is
// on file (ErrTransferAwaitingSettlement before), and the database refuses
// it too (migration 000026). A journal recorded here for the first time is
// on the SETTLEMENT basis. A resubmitted transfer keeps the journal of its
// earlier posting, and general-ledger-svc answers the same journal again
// (it dedupes on the transfer id): that journal keeps the basis it was
// posted on.
func (s *PgStore) MarkTransferLedgerPosted(ctx context.Context, tenantID, transferID, sourceJournalID, actorPrincipalID string) (*domain.TreasuryTransfer, error) {
	var t domain.TreasuryTransfer
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, source_journal_id=$4::text,
				accounting_basis = CASE WHEN source_journal_id = $4::text THEN accounting_basis ELSE $5 END,
				updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status='SUBMITTED' AND is_cross_entity AND settled_at IS NOT NULL
			RETURNING `+treasuryTransferColumns,
			transferID, tenantID, domain.TransferLedgerPosted, sourceJournalID, domain.AccountingBasisSettlement)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		return s.enqueueTreasuryTransferEvent(ctx, tx, "ledger-posted", "treasury_transfer.ledger_posted", &t, actorPrincipalID, map[string]any{
			"transfer_id":                t.TransferID,
			"tenant_id":                  t.TenantID,
			"status":                     t.Status,
			"source_journal_id":          t.SourceJournalID,
			"amount":                     t.Amount,
			"currency_code":              t.CurrencyCode,
			"accounting_basis":           t.AccountingBasis,
			"settled_at":                 t.SettledAt,
			"settlement_payment_id":      t.SettlementPaymentID,
			"settlement_finality_source": t.SettlementFinalitySource,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundAwaitingSettlementOrInvalid(ctx, tenantID, transferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// MarkTransferIntercompanyPaired records intercompany-accounting-svc's
// pairing entry. TR-16 (A28): it emits treasury-transfer.intercompany-paired
// with the entry and the journal it pairs, in the same transaction.
//
// T8 containment: only once BNK-07's settlement evidence is on file. A
// transfer whose journal was posted at submission, before that rule, waits
// for its settlement before it is paired.
func (s *PgStore) MarkTransferIntercompanyPaired(ctx context.Context, tenantID, transferID, intercompanyEntryID, actorPrincipalID string) (*domain.TreasuryTransfer, error) {
	var t domain.TreasuryTransfer
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, intercompany_entry_id=$4, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status='LEDGER_POSTED' AND settled_at IS NOT NULL
			RETURNING `+treasuryTransferColumns,
			transferID, tenantID, domain.TransferIntercompanyPaired, intercompanyEntryID)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		return s.enqueueTreasuryTransferEvent(ctx, tx, "intercompany-paired", "treasury_transfer.intercompany_paired", &t, actorPrincipalID, map[string]any{
			"transfer_id":           t.TransferID,
			"tenant_id":             t.TenantID,
			"status":                t.Status,
			"intercompany_entry_id": t.IntercompanyEntryID,
			"source_journal_id":     t.SourceJournalID,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundAwaitingSettlementOrInvalid(ctx, tenantID, transferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// AmendTreasuryTransfer changes the transfer's protected fields while
// still DRAFT and recomputes protected_field_hash from the new values —
// only the maker may do this, enforced by fetch-then-compare (same idiom
// as ApproveTreasuryTransfer's self-approval check).
func (s *PgStore) AmendTreasuryTransfer(ctx context.Context, p domain.AmendTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	existing, err := s.GetTreasuryTransfer(ctx, p.TenantID, p.TransferID)
	if err != nil {
		return nil, err
	}
	if existing.MakerPrincipalID != p.ActorPrincipalID {
		return nil, domain.ErrOnlyMakerMayModifyTransfer
	}
	hash := transferSubjectHash(p.Amount, p.CurrencyCode, p.SourceBankAccountID, p.TargetBankAccountID, p.ValueDate, p.Purpose, p.TransferType, p.ChargeBearer)
	var t domain.TreasuryTransfer
	err = s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers
			SET source_bank_account_id=$3, target_bank_account_id=$4, amount=$5, currency_code=$6, protected_field_hash=$7,
			    is_cross_entity=$8, value_date=$9::date, purpose=$10, transfer_type=NULLIF($11, ''), charge_bearer=NULLIF($12, ''), updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status='DRAFT'
			RETURNING `+treasuryTransferColumns,
			p.TransferID, p.TenantID, p.SourceBankAccountID, p.TargetBankAccountID, p.Amount, p.CurrencyCode, hash, p.IsCrossEntity, p.ValueDate, p.Purpose, p.TransferType, p.ChargeBearer)
		return scanTreasuryTransfer(row, &t)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, p.TenantID, p.TransferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// SubmitTransferForApproval is the maker's own DRAFT->PENDING_APPROVAL
// command — distinct from MarkTransferSubmitted, which records BNK-06
// accepting the payment attempt much later in the lifecycle. Only the
// maker may submit their own draft.
//
// TR-02: submitting puts the draft's amount in flight, so liquidity is
// decided in the same transaction, on the values the UPDATE returns — the
// row lock it takes keeps an amend from changing them under the check.
func (s *PgStore) SubmitTransferForApproval(ctx context.Context, p domain.SubmitTransferForApprovalParams) (*domain.TreasuryTransfer, error) {
	existing, err := s.GetTreasuryTransfer(ctx, p.TenantID, p.TransferID)
	if err != nil {
		return nil, err
	}
	if existing.MakerPrincipalID != p.ActorPrincipalID {
		return nil, domain.ErrOnlyMakerMayModifyTransfer
	}
	var t domain.TreasuryTransfer
	err = s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status='DRAFT'
			RETURNING `+treasuryTransferColumns,
			p.TransferID, p.TenantID, domain.TransferPendingApproval)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		if err := lockSourceAccountLiquidity(ctx, tx, p.TenantID, t.SourceBankAccountID); err != nil {
			return err
		}
		return checkTransferLiquidity(ctx, tx, p.TenantID, t.SourceBankAccountID, t.CurrencyCode, t.Amount, t.TransferID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, p.TenantID, p.TransferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// CancelBeforeSubmission moves DRAFT/PENDING_APPROVAL/APPROVED/AUTHORIZED
// straight to the terminal CANCELLED state — the same set
// domain.CanCancelBeforeSubmission names: the bank has not seen any of
// them. Only the maker may cancel their own transfer.
func (s *PgStore) CancelBeforeSubmission(ctx context.Context, p domain.CancelBeforeSubmissionParams) (*domain.TreasuryTransfer, error) {
	existing, err := s.GetTreasuryTransfer(ctx, p.TenantID, p.TransferID)
	if err != nil {
		return nil, err
	}
	if existing.MakerPrincipalID != p.ActorPrincipalID {
		return nil, domain.ErrOnlyMakerMayModifyTransfer
	}
	var t domain.TreasuryTransfer
	err = s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, cancel_reason=$4, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status IN ('DRAFT','PENDING_APPROVAL','APPROVED','AUTHORIZED')
			RETURNING `+treasuryTransferColumns,
			p.TransferID, p.TenantID, domain.TransferCancelled, p.Reason)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		// Enqueue treasury_transfer.cancelled event
		return s.enqueueTreasuryTransferEvent(ctx, tx, "cancelled", "treasury_transfer.cancelled", &t, p.ActorPrincipalID, map[string]any{
			"transfer_id":     t.TransferID,
			"tenant_id":       t.TenantID,
			"status":          t.Status,
			"cancel_reason":   t.CancelReason,
			"actor_principal": p.ActorPrincipalID,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, p.TenantID, p.TransferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// MarkTransferReturned is an operator action (not maker-restricted) — the
// bank has already seen the transfer (SUBMITTED/LEDGER_POSTED/
// INTERCOMPANY_PAIRED) and returned it unexecuted.
func (s *PgStore) MarkTransferReturned(ctx context.Context, p domain.MarkTransferReturnedParams) (*domain.TreasuryTransfer, error) {
	var t domain.TreasuryTransfer
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers SET status=$3, return_reason=$4, return_source=$5, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND status IN ('SUBMITTED','LEDGER_POSTED','INTERCOMPANY_PAIRED')
			RETURNING `+treasuryTransferColumns,
			p.TransferID, p.TenantID, domain.TransferReturned, p.Reason, domain.ReturnSourceOperator)
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		// Enqueue treasury_transfer.returned event
		return s.enqueueTreasuryTransferEvent(ctx, tx, "returned", "treasury_transfer.returned", &t, p.ActorPrincipalID, map[string]any{
			"transfer_id":     t.TransferID,
			"tenant_id":       t.TenantID,
			"status":          t.Status,
			"return_reason":   t.ReturnReason,
			"actor_principal": p.ActorPrincipalID,
			"return_source":   t.ReturnSource,
		})
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, p.TenantID, p.TransferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ResolveTreasuryTransfer moves a RETURNED transfer onward: RESUBMIT
// clears the failed attempt's correlation ids and the prior checker (a
// resubmission needs a fresh maker-checker cycle, not the old approval)
// and returns it to PENDING_APPROVAL; CANCEL is terminal.
func (s *PgStore) ResolveTreasuryTransfer(ctx context.Context, p domain.ResolveTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	if p.Resolution != domain.ResolutionResubmit && p.Resolution != domain.ResolutionCancel {
		return nil, domain.ErrInvalidResolution
	}
	var t domain.TreasuryTransfer
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		var row pgx.Row
		if p.Resolution == domain.ResolutionResubmit {
			// A fresh maker-checker cycle: the prior checker, the prior
			// cross-entity authorizer and the failed attempt's id are
			// cleared, not reused. The journal and intercompany entry of an
			// earlier posting are kept (T8 containment, ZS-FIN-CTO-002 P0
			// "preserve existing data"): they are the accounting a return
			// correction (T9) must reverse, and general-ledger-svc and
			// intercompany-accounting-svc answer the same ones again when
			// the resubmission settles. Any settlement BNK-07 reported for
			// the returned payment is cleared (TR-05): it cannot complete
			// the new one. treasury_transfer.returned carries it.
			//
			// TR-06: the resubmission is a new payment generation, so
			// BNK-06 sends a new payment instead of handing back the old
			// attempt. Unless BNK-07 recorded the return, the old payment
			// may still be live, and the new one waits for BNK-07
			// (prior_payment_open; ZS-SVC-E-001 §2 invariant 16).
			//
			// TR-15b4b: the rail calendars the last approval and release
			// relied on go with them (migration 000039 requires it); the new
			// approval and release are checked again. The returned cycle's
			// pairs stay on its approved / submitted events.
			row = tx.QueryRow(ctx, `
				UPDATE treasury_transfers
				SET status=$3, resolution_note=$4, updated_at=now(),
				    checker_principal_id='', authorizer_principal_id='',
				    payment_attempt_id='',
				    approval_rail_profile_id=NULL, approval_rail_profile_digest=NULL,
				    dispatch_rail_profile_id=NULL, dispatch_rail_profile_digest=NULL,
				    settled_at=NULL, settlement_payment_id='', settlement_finality_source='',
				    payment_generation=payment_generation+1,
				    prior_payment_open=(return_source <> $5), return_source=''
				WHERE transfer_id=$1 AND tenant_id=$2 AND status='RETURNED'
				RETURNING `+treasuryTransferColumns,
				p.TransferID, p.TenantID, domain.TransferPendingApproval, p.Note, domain.ReturnSourceBank)
		} else {
			row = tx.QueryRow(ctx, `
				UPDATE treasury_transfers
				SET status=$3, resolution_note=$4, updated_at=now()
				WHERE transfer_id=$1 AND tenant_id=$2 AND status='RETURNED'
				RETURNING `+treasuryTransferColumns,
				p.TransferID, p.TenantID, domain.TransferCancelled, p.Note)
		}
		if err := scanTreasuryTransfer(row, &t); err != nil {
			return err
		}
		// TR-02: a resubmitted transfer is back in flight; a RETURNED one
		// reserved nothing, so its liquidity is decided again.
		if p.Resolution == domain.ResolutionResubmit {
			if err := lockSourceAccountLiquidity(ctx, tx, p.TenantID, t.SourceBankAccountID); err != nil {
				return err
			}
			if err := checkTransferLiquidity(ctx, tx, p.TenantID, t.SourceBankAccountID, t.CurrencyCode, t.Amount, t.TransferID); err != nil {
				return err
			}
		}
		// Enqueue treasury_transfer.cancelled event only for CANCEL resolution
		if p.Resolution == domain.ResolutionCancel {
			return s.enqueueTreasuryTransferEvent(ctx, tx, "cancelled", "treasury_transfer.cancelled", &t, p.ActorPrincipalID, map[string]any{
				"transfer_id":     t.TransferID,
				"tenant_id":       t.TenantID,
				"status":          t.Status,
				"resolution_note": t.ResolutionNote,
				"actor_principal": p.ActorPrincipalID,
			})
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.notFoundOrInvalidTransfer(ctx, p.TenantID, p.TransferID)
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// CompleteSettledTransfer moves a transfer to COMPLETED only once BNK-07
// has reported it settled (TR-05; ZS-SVC-E-001 §2 invariant 18, "Payment
// initiation does not equal payment settlement"). The predecessor is
// SUBMITTED for a same-entity transfer and INTERCOMPANY_PAIRED for a
// cross-entity one. Without settlement evidence on file it changes
// nothing and returns the transfer as it is: the transfer is awaiting
// settlement, which is not an error.
func (s *PgStore) CompleteSettledTransfer(ctx context.Context, tenantID, transferID string) (*domain.TreasuryTransfer, error) {
	var t domain.TreasuryTransfer
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if err := scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers WHERE transfer_id=$1 AND tenant_id=$2 FOR UPDATE`, transferID, tenantID), &t); err != nil {
			return err
		}
		_, err := completeIfSettledInTx(ctx, s, tx, &t)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrTransferNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// completeIfSettledInTx completes t (locked by the caller) when its
// settlement evidence is on file and its own steps are done; otherwise it
// leaves it. Reports whether it completed it.
func completeIfSettledInTx(ctx context.Context, s *PgStore, tx pgx.Tx, t *domain.TreasuryTransfer) (bool, error) {
	ready := (t.Status == domain.TransferSubmitted && !t.IsCrossEntity) || t.Status == domain.TransferIntercompanyPaired
	if t.SettledAt == nil || !ready {
		return false, nil
	}
	row := tx.QueryRow(ctx, `
		UPDATE treasury_transfers SET status=$3, updated_at=now()
		WHERE transfer_id=$1 AND tenant_id=$2 AND status=$4 AND settled_at IS NOT NULL
		RETURNING `+treasuryTransferColumns,
		t.TransferID, t.TenantID, domain.TransferCompleted, t.Status)
	if err := scanTreasuryTransfer(row, t); err != nil {
		return false, err
	}
	// treasury_transfer.settled is now emitted on real settlement, with
	// its evidence, not on submission.
	return true, s.enqueueTreasuryTransferEvent(ctx, tx, "settled", "treasury_transfer.settled", t, systemPaymentStatusActor, map[string]any{
		"transfer_id":                t.TransferID,
		"tenant_id":                  t.TenantID,
		"status":                     t.Status,
		"settled_at":                 t.SettledAt,
		"settlement_payment_id":      t.SettlementPaymentID,
		"settlement_finality_source": t.SettlementFinalitySource,
	})
}

// systemPaymentStatusActor is the actor recorded for transitions made on
// BNK-07's report rather than a person's command.
const systemPaymentStatusActor = "system:treasury-svc:payment-status-consumer"

// ApplyPaymentFinalityInTx applies what BNK-07 reports about a transfer's
// payment, inside the caller's (the inbox's) transaction. TR-05.
//
//   - SETTLED, no open conflict: the evidence is recorded once, and the
//     transfer completes if its own steps are done. A cross-entity transfer
//     still posting its journal or pairing completes when Execute finishes
//     them.
//   - REJECTED, RETURNED, CANCELLED, no open conflict: a transfer the bank
//     has (SUBMITTED, LEDGER_POSTED, INTERCOMPANY_PAIRED) becomes RETURNED,
//     so resolve (resubmit or cancel) applies. A COMPLETED one cannot
//     change: ErrSettledTransferReversed.
//   - An open conflict, any other status, or a report about a transfer
//     already past it: nothing changes.
//
// The returned string is the outcome, for the inbox receipt.
func (s *PgStore) ApplyPaymentFinalityInTx(ctx context.Context, tx pgx.Tx, tenantID string, f domain.PaymentFinality) (string, error) {
	var t domain.TreasuryTransfer
	err := scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers WHERE transfer_id::text=$1 AND tenant_id=$2 FOR UPDATE`, f.TransferID, tenantID), &t)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrTransferNotFound
	}
	if err != nil {
		return "", err
	}
	if f.HasOpenConflict {
		return "awaiting-conflict-resolution", nil
	}
	// TR-06: which payment generation the report is about.
	gen := f.Generation
	if gen < 1 {
		gen = 1
	}
	switch {
	case gen > t.PaymentGeneration:
		return "", fmt.Errorf("%w: BNK-07 reports payment generation %d, the transfer is at %d", domain.ErrInvalidTransferTransition, gen, t.PaymentGeneration)
	case gen < t.PaymentGeneration:
		return applySupersededPaymentInTx(ctx, tx, &t, gen, f)
	}
	switch f.Status {
	case domain.PaymentSettled:
		ref, err := s.applyPaymentSettledInTx(ctx, tx, tenantID, &t, f)
		if err != nil {
			return "", err
		}
		// TR-05c3: the payment that settled the transfer, settled or confirmed by a statement line (TR-05c2), evidences
		// the transfer's debit leg with the bank's dates; whatever else the report did.
		if err := recordDebitLegInTx(ctx, tx, &t, f); err != nil {
			return "", err
		}
		return ref, nil

	case domain.PaymentRejected, domain.PaymentReturned, domain.PaymentCancelled:
		switch {
		case domain.CanMarkTransferReturned(t.Status):
			reason := fmt.Sprintf("bank reported the payment %s (BNK-07 payment %s, %s)", f.Status, f.PaymentID, f.FinalitySource)
			if err := returnTransferInTx(ctx, s, tx, &t, reason, systemPaymentStatusActor); err != nil {
				return "", err
			}
			return "returned", nil
		case t.Status == domain.TransferCompleted:
			// TR-05e (T10): the transfer stays COMPLETED; a return of its settling payment is a linked return
			// aggregate. A rejection, a cancellation or another payment's return contradicts the settlement and is
			// refused (quarantined).
			return s.reportTransferReturnInTx(ctx, tx, &t, gen, f)
		case t.Status == domain.TransferReturned && t.ReturnSource != domain.ReturnSourceBank:
			// TR-06: the bank confirms an operator's return, so the
			// payment is resolved and a resubmission need not wait.
			if _, err := tx.Exec(ctx, `UPDATE treasury_transfers SET return_source=$3, updated_at=now()
				WHERE transfer_id=$1 AND tenant_id=$2 AND status='RETURNED'`, t.TransferID, tenantID, domain.ReturnSourceBank); err != nil {
				return "", err
			}
			return "return-confirmed-by-bank", nil
		case t.Status == domain.TransferReturned || t.Status == domain.TransferCancelled || t.Status == domain.TransferRejected:
			return "already-" + strings.ToLower(t.Status), nil
		default:
			// The bank reports on a payment treasury has not recorded as
			// sent (Execute stopped between BNK-06 and recording it).
			return "", fmt.Errorf("%w: BNK-07 reports payment %s %s, but the transfer is %s", domain.ErrInvalidTransferTransition, f.PaymentID, f.Status, t.Status)
		}
	}
	return "no-finality", nil
}

// applyPaymentSettledInTx applies BNK-07's SETTLED report to the transfer (locked by the caller) and says what it did.
func (s *PgStore) applyPaymentSettledInTx(ctx context.Context, tx pgx.Tx, tenantID string, t *domain.TreasuryTransfer, f domain.PaymentFinality) (string, error) {
	switch t.Status {
	case domain.TransferRejected, domain.TransferCancelled, domain.TransferReturned:
		if t.ReturnSource == domain.ReturnSourceBank {
			// BNK-07 reaches RETURNED/CANCELLED only after SETTLED,
			// never the reverse: this is the earlier report arriving
			// late.
			return "settlement-after-return-ignored", nil
		}
		// TR-06: an operator's return, a rejection or a cancellation
		// is not the bank's word that no money moved.
		return "", fmt.Errorf("%w: transfer %s is %s, BNK-07 payment %s is SETTLED", domain.ErrReturnedPaymentSettled, t.TransferID, t.Status, f.PaymentID)
	case domain.TransferCompleted:
		return "already-completed", nil
	case domain.TransferDraft, domain.TransferPendingApproval:
		// Never submitted to BNK-06, or resubmitted after a return
		// (whose old settlement report this is): not this transfer's
		// payment as it stands.
		return "", fmt.Errorf("%w: BNK-07 reports payment %s SETTLED, but the transfer is %s", domain.ErrInvalidTransferTransition, f.PaymentID, t.Status)
	}
	if t.SettledAt == nil {
		row := tx.QueryRow(ctx, `
			UPDATE treasury_transfers
			SET settled_at=$3, settlement_payment_id=$4, settlement_finality_source=$5, updated_at=now()
			WHERE transfer_id=$1 AND tenant_id=$2 AND settled_at IS NULL
			RETURNING `+treasuryTransferColumns,
			t.TransferID, tenantID, f.ObservedAt, f.PaymentID, f.FinalitySource)
		if err := scanTreasuryTransfer(row, t); err != nil {
			return "", err
		}
	}
	completed, err := completeIfSettledInTx(ctx, s, tx, t)
	if err != nil {
		return "", err
	}
	if completed {
		return "completed", nil
	}
	return "settlement-recorded", nil
}

// applySupersededPaymentInTx handles BNK-07's report about a payment a
// resubmission has replaced (TR-06). Its refusal resolves it, which frees
// the next payment if it was waiting (ZS-SVC-E-001 §2 invariant 16). Its
// settlement means money may have moved twice: held for review.
func applySupersededPaymentInTx(ctx context.Context, tx pgx.Tx, t *domain.TreasuryTransfer, gen int, f domain.PaymentFinality) (string, error) {
	switch f.Status {
	case domain.PaymentSettled:
		return "", fmt.Errorf("%w: transfer %s payment generation %d (BNK-07 payment %s) settled after it was replaced by generation %d",
			domain.ErrReturnedPaymentSettled, t.TransferID, gen, f.PaymentID, t.PaymentGeneration)
	case domain.PaymentRejected, domain.PaymentReturned, domain.PaymentCancelled:
		closed := t.Status == domain.TransferCompleted || t.Status == domain.TransferRejected || t.Status == domain.TransferCancelled
		if gen == t.PaymentGeneration-1 && t.PriorPaymentOpen && !closed {
			if _, err := tx.Exec(ctx, `UPDATE treasury_transfers SET prior_payment_open=false, updated_at=now()
				WHERE transfer_id=$1 AND tenant_id=$2 AND payment_generation=$3`, t.TransferID, t.TenantID, t.PaymentGeneration); err != nil {
				return "", err
			}
			return "previous-payment-resolved", nil
		}
		return "superseded-payment-already-resolved", nil
	}
	return "superseded-payment-no-finality", nil
}

// returnTransferInTx is MarkTransferReturned's transition inside a caller's
// transaction.
func returnTransferInTx(ctx context.Context, s *PgStore, tx pgx.Tx, t *domain.TreasuryTransfer, reason, actorID string) error {
	row := tx.QueryRow(ctx, `
		UPDATE treasury_transfers SET status=$3, return_reason=$4, return_source=$5, updated_at=now()
		WHERE transfer_id=$1 AND tenant_id=$2 AND status IN ('SUBMITTED','LEDGER_POSTED','INTERCOMPANY_PAIRED')
		RETURNING `+treasuryTransferColumns,
		t.TransferID, t.TenantID, domain.TransferReturned, reason, domain.ReturnSourceBank)
	if err := scanTreasuryTransfer(row, t); err != nil {
		return err
	}
	payload := map[string]any{
		"transfer_id":     t.TransferID,
		"tenant_id":       t.TenantID,
		"status":          t.Status,
		"return_reason":   t.ReturnReason,
		"actor_principal": actorID,
		"return_source":   t.ReturnSource,
	}
	if t.SettledAt != nil {
		// Settled, then returned before its own steps finished: the
		// settlement is kept in the history (a resubmission clears it).
		payload["settled_at"] = t.SettledAt
		payload["settlement_payment_id"] = t.SettlementPaymentID
		payload["settlement_finality_source"] = t.SettlementFinalitySource
	}
	return s.enqueueTreasuryTransferEvent(ctx, tx, "returned", "treasury_transfer.returned", t, actorID, payload)
}
