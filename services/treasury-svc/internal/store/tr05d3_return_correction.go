package store

// Tracker TR-05d3 (CTO directive ZS-FIN-CTO-003 Q8-Q11; migration 000035): a verified return's fee breakdown, and the
// record of its accounting correction. See domain/tr05d3_return_correction.go. The general-ledger and intercompany
// calls are the handler's; this records what they answered, so no database lock is held across them.

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

// maxPendingDetail bounds the recorded reason detail (a downstream message can be long).
const maxPendingDetail = 1000

// addBreakdown adds the fee breakdown to an event's data, when one is recorded.
func addBreakdown(data map[string]any, r *domain.TransferReturn) {
	data["breakdown_recorded"] = r.NetCreditedAmount != ""
	if r.NetCreditedAmount == "" {
		return
	}
	data["net_credited_amount"] = string(r.NetCreditedAmount)
	data["fee_withheld_amount"] = string(r.FeeWithheldAmount)
	data["breakdown_evidence_ref"] = r.BreakdownEvidenceRef
	data["breakdown_version"] = r.BreakdownVersion
	if r.FeeBearer != "" {
		data["fee_bearer"] = r.FeeBearer
	}
}

// RecordReturnBreakdown records the breakdown of a return verified without one, or replaces it until it is verified.
// The gross amount is the verified returned amount; net and fee must add up to it exactly.
func (s *PgStore) RecordReturnBreakdown(ctx context.Context, p domain.RecordReturnBreakdownParams) (*domain.TransferReturn, error) {
	var out domain.TransferReturn
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		t, r, err := lockTransferReturn(ctx, tx, p.TenantID, p.TransferID, p.ReturnID)
		if err != nil {
			return err
		}
		if !domain.CanRecordReturnBreakdown(r) {
			return fmt.Errorf("%w: return %s is %s and its breakdown %s", domain.ErrInvalidReturnTransition, r.ReturnID, r.Status,
				map[bool]string{true: "is verified", false: "can be recorded only after the return is verified"}[r.BreakdownVerifiedBy != nil])
		}
		b, err := domain.ValidateReturnBreakdown(p.Breakdown, r.ReturnedAmount)
		if err != nil {
			return err
		}
		if err := scanTransferReturn(tx.QueryRow(ctx, `
			UPDATE treasury_transfer_returns
			   SET net_credited_amount = $5::numeric, fee_withheld_amount = $6::numeric, fee_bearer = NULLIF($7::text, ''),
			       breakdown_evidence_ref = $8, breakdown_recorded_by = $9, breakdown_recorded_at = now(),
			       breakdown_version = breakdown_version + 1
			 WHERE return_id::text = $1 AND tenant_id = $2 AND status = $3 AND breakdown_version = $4 AND breakdown_verified_by IS NULL
			RETURNING `+transferReturnColumns,
			r.ReturnID, p.TenantID, r.Status, r.BreakdownVersion, string(b.NetCreditedAmount), string(b.FeeWithheldAmount), b.FeeBearer,
			b.EvidenceRef, p.ActorPrincipalID), &out); err != nil {
			return err
		}
		data := map[string]any{
			"return_id": out.ReturnID, "transfer_id": out.TransferID, "tenant_id": out.TenantID, "status": out.Status,
			"returned_amount": string(out.ReturnedAmount), "currency_code": out.CurrencyCode,
			"breakdown_recorded_by": out.BreakdownRecordedBy,
		}
		addBreakdown(data, &out)
		return s.enqueueTransferReturnEvent(ctx, tx, "breakdown-recorded", t, &out, p.ActorPrincipalID, data)
	})
	if err != nil {
		return nil, transferReturnStoreErr(err)
	}
	return &out, nil
}

// VerifyReturnBreakdown verifies the breakdown recording the verifier read, by someone other than who recorded it.
func (s *PgStore) VerifyReturnBreakdown(ctx context.Context, p domain.VerifyReturnBreakdownParams) (*domain.TransferReturn, error) {
	var out domain.TransferReturn
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		t, r, err := lockTransferReturn(ctx, tx, p.TenantID, p.TransferID, p.ReturnID)
		if err != nil {
			return err
		}
		switch {
		case !domain.CanVerifyReturnBreakdown(r):
			return fmt.Errorf("%w: return %s is %s with no unverified breakdown", domain.ErrInvalidReturnTransition, r.ReturnID, r.Status)
		case p.BreakdownVersion != r.BreakdownVersion:
			return fmt.Errorf("%w: version %d was read, version %d is recorded", domain.ErrReturnBreakdownChanged, p.BreakdownVersion, r.BreakdownVersion)
		case p.ActorPrincipalID == r.BreakdownRecordedBy:
			return domain.ErrReturnSelfVerification
		}
		if err := scanTransferReturn(tx.QueryRow(ctx, `
			UPDATE treasury_transfer_returns SET breakdown_verified_by = $5, breakdown_verified_at = now()
			 WHERE return_id::text = $1 AND tenant_id = $2 AND status = $3 AND breakdown_version = $4 AND breakdown_verified_by IS NULL
			RETURNING `+transferReturnColumns,
			r.ReturnID, p.TenantID, r.Status, p.BreakdownVersion, p.ActorPrincipalID), &out); err != nil {
			return err
		}
		data := map[string]any{
			"return_id": out.ReturnID, "transfer_id": out.TransferID, "tenant_id": out.TenantID, "status": out.Status,
			"returned_amount": string(out.ReturnedAmount), "currency_code": out.CurrencyCode,
			"breakdown_recorded_by": out.BreakdownRecordedBy, "breakdown_verified_by": *out.BreakdownVerifiedBy,
		}
		addBreakdown(data, &out)
		return s.enqueueTransferReturnEvent(ctx, tx, "breakdown-verified", t, &out, p.ActorPrincipalID, data)
	})
	if err != nil {
		return nil, transferReturnStoreErr(err)
	}
	return &out, nil
}

// GetTransferReturn reads a transfer and one of its returns.
func (s *PgStore) GetTransferReturn(ctx context.Context, tenantID, transferID, returnID string) (*domain.TreasuryTransfer, *domain.TransferReturn, error) {
	var t *domain.TreasuryTransfer
	var r *domain.TransferReturn
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		t, r, err = lockTransferReturn(ctx, tx, tenantID, transferID, returnID)
		return err
	})
	if err != nil {
		return nil, nil, transferReturnStoreErr(err)
	}
	return t, r, nil
}

// RecordReturnCorrectionOutcome records one correction attempt: RECONCILED, or CORRECTION_PENDING with its reason.
// A journal or intercompany correction an earlier attempt recorded is kept; a different one is refused (the downstream
// identities are treasury-return:<return_id>, so a second one means something else posted under it). A return
// already RECONCILED (a concurrent attempt finished it) is returned as it is.
func (s *PgStore) RecordReturnCorrectionOutcome(ctx context.Context, o domain.ReturnCorrectionOutcome) (*domain.TransferReturn, error) {
	var out domain.TransferReturn
	err := s.withRLS(ctx, o.TenantID, func(tx pgx.Tx) error {
		t, r, err := lockTransferReturn(ctx, tx, o.TenantID, o.TransferID, o.ReturnID)
		if err != nil {
			return err
		}
		if r.Status == domain.ReturnReconciled {
			out = *r
			return nil
		}
		if !domain.CanCorrectReturn(r.Status) {
			return fmt.Errorf("%w: return %s is %s", domain.ErrInvalidReturnTransition, r.ReturnID, r.Status)
		}
		journalID, err := keepRecorded("correction journal", r.CorrectionJournalID, o.CorrectionJournalID)
		if err != nil {
			return err
		}
		icID, err := keepRecorded("intercompany correction", r.IntercompanyCorrectionID, o.IntercompanyCorrectionID)
		if err != nil {
			return err
		}
		status, fact, reason, detail := domain.ReturnReconciled, "reconciled", "", ""
		if o.PendingReason != "" {
			status, fact, reason, detail = domain.ReturnCorrectionPending, "correction-blocked", o.PendingReason, truncateRunes(o.PendingDetail, maxPendingDetail)
		}
		if err := scanTransferReturn(tx.QueryRow(ctx, `
			UPDATE treasury_transfer_returns
			   SET status = $5::text, correction_pending_reason = NULLIF($6::text, ''), correction_pending_detail = NULLIF($7::text, ''),
			       correction_journal_id = NULLIF($8::text, ''), intercompany_correction_id = NULLIF($9::text, ''),
			       correction_attempts = correction_attempts + 1, correction_attempted_by = $10::text, correction_attempted_at = now(),
			       correction_accountable_by = NULLIF($11::text, ''),
			       reconciled_by = CASE WHEN $5::text = 'RECONCILED' THEN $10::text END,
			       reconciled_at = CASE WHEN $5::text = 'RECONCILED' THEN now() END
			 WHERE return_id::text = $1 AND tenant_id = $2 AND status = $3 AND correction_attempts = $4
			RETURNING `+transferReturnColumns,
			r.ReturnID, o.TenantID, r.Status, r.CorrectionAttempts, status, reason, detail, journalID, icID, o.ActorPrincipalID, o.Accountable()), &out); err != nil {
			return err
		}
		data := map[string]any{
			"return_id": out.ReturnID, "transfer_id": out.TransferID, "tenant_id": out.TenantID, "legal_entity_id": out.LegalEntityID,
			"status": out.Status, "previous_status": r.Status, "returned_amount": string(out.ReturnedAmount), "currency_code": out.CurrencyCode,
			"value_date": out.ValueDate, "correction_attempts": out.CorrectionAttempts, "correction_attempted_by": out.CorrectionAttemptedBy,
			"is_cross_entity": t.IsCrossEntity,
		}
		if out.CorrectionJournalID != "" {
			data["correction_journal_id"] = out.CorrectionJournalID
			data["original_journal_id"] = t.SourceJournalID
		}
		if out.IntercompanyCorrectionID != "" {
			data["intercompany_correction_id"] = out.IntercompanyCorrectionID
			data["intercompany_entry_id"] = t.IntercompanyEntryID
		}
		if reason != "" {
			data["correction_pending_reason"], data["correction_pending_detail"] = out.CorrectionPendingReason, out.CorrectionPendingDetail
		} else {
			data["reconciled_by"] = *out.ReconciledBy
		}
		addBreakdown(data, &out)
		if o.CorrectionIdentity != "" {
			// TR-05d4c: how this attempt reached general-ledger-svc and intercompany-accounting-svc.
			data["correction_identity"] = o.CorrectionIdentity
		}
		if out.CorrectionAccountableBy != "" {
			// TR-05b3: the person accountable for the attempt, apart from who made it (the resumer, when it retried).
			data["correction_accountable_by"] = out.CorrectionAccountableBy
		}
		return s.enqueueTransferReturnEvent(ctx, tx, fact, t, &out, o.ActorPrincipalID, data)
	})
	if err != nil {
		return nil, transferReturnStoreErr(err)
	}
	return &out, nil
}

// keepRecorded is the id to record: the one already recorded, or the one this attempt got.
func keepRecorded(what, recorded, got string) (string, error) {
	switch {
	case recorded == "":
		return got, nil
	case got == "" || got == recorded:
		return recorded, nil
	default:
		return "", fmt.Errorf("%w: %s %s is recorded, this attempt got %s", domain.ErrReturnCorrectionConflict, what, recorded, got)
	}
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// ListReturnCorrections is a paying entity's recovery queue: verified returns not yet corrected, and returns pending
// correction with why, oldest attempt first (never attempted before attempted). truncated says more remain.
func (s *PgStore) ListReturnCorrections(ctx context.Context, tenantID, legalEntityID string, limit int) ([]domain.TransferReturn, bool, error) {
	var out []domain.TransferReturn
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+transferReturnColumns+` FROM treasury_transfer_returns
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND status IN ('VERIFIED', 'CORRECTION_PENDING')
			ORDER BY correction_attempted_at NULLS FIRST, verified_at, return_id LIMIT $3`, tenantID, legalEntityID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r domain.TransferReturn
			if err := scanTransferReturn(rows, &r); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, false, transferReturnStoreErr(err)
	}
	truncated := len(out) > limit
	if truncated {
		out = out[:limit]
	}
	if out == nil {
		out = []domain.TransferReturn{}
	}
	return out, truncated, nil
}
