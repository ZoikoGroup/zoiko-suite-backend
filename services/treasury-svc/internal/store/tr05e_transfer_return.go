package store

// Tracker TR-05e (CTO directive T10; migration 000031): the linked return aggregate of a COMPLETED transfer. See
// domain/tr05e_transfer_return.go.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
	"zoiko.io/treasury-svc/internal/domain"
)

const transferReturnColumns = `
	return_id, tenant_id, legal_entity_id::text, transfer_id::text, payment_id, payment_generation, status,
	reported_payment_status, finality_source, source_event_id, source_payload_hash, reported_at,
	returned_amount::text, COALESCE(currency_code, ''), COALESCE(to_char(value_date, 'YYYY-MM-DD'), ''),
	COALESCE(evidence_ref, ''), COALESCE(reason, ''), evidence_version, COALESCE(evidence_recorded_by, ''), evidence_recorded_at,
	verified_by, verified_at, residual::text, COALESCE(dispute_reason, ''), disputed_by, disputed_at,
	created_at, updated_at,
	net_credited_amount::text, fee_withheld_amount::text, COALESCE(fee_bearer, ''), COALESCE(breakdown_evidence_ref, ''),
	breakdown_version, COALESCE(breakdown_recorded_by, ''), breakdown_recorded_at, breakdown_verified_by, breakdown_verified_at,
	COALESCE(correction_journal_id, ''), COALESCE(intercompany_correction_id, ''), COALESCE(correction_pending_reason, ''),
	COALESCE(correction_pending_detail, ''), correction_attempts, COALESCE(correction_attempted_by, ''), correction_attempted_at,
	reconciled_by, reconciled_at, COALESCE(correction_accountable_by, '')`

func scanTransferReturn(row pgx.Row, r *domain.TransferReturn) error {
	// The amount and residual are NULL until evidence is recorded and verified; Decimal refuses an empty value.
	var amount, residual, net, fee *string
	if err := row.Scan(&r.ReturnID, &r.TenantID, &r.LegalEntityID, &r.TransferID, &r.PaymentID, &r.PaymentGeneration, &r.Status,
		&r.ReportedPaymentStatus, &r.FinalitySource, &r.SourceEventID, &r.SourcePayloadHash, &r.ReportedAt,
		&amount, &r.CurrencyCode, &r.ValueDate,
		&r.EvidenceRef, &r.Reason, &r.EvidenceVersion, &r.EvidenceRecordedBy, &r.EvidenceRecordedAt,
		&r.VerifiedBy, &r.VerifiedAt, &residual, &r.DisputeReason, &r.DisputedBy, &r.DisputedAt,
		&r.CreatedAt, &r.UpdatedAt,
		&net, &fee, &r.FeeBearer, &r.BreakdownEvidenceRef,
		&r.BreakdownVersion, &r.BreakdownRecordedBy, &r.BreakdownRecordedAt, &r.BreakdownVerifiedBy, &r.BreakdownVerifiedAt,
		&r.CorrectionJournalID, &r.IntercompanyCorrectionID, &r.CorrectionPendingReason,
		&r.CorrectionPendingDetail, &r.CorrectionAttempts, &r.CorrectionAttemptedBy, &r.CorrectionAttemptedAt,
		&r.ReconciledBy, &r.ReconciledAt, &r.CorrectionAccountableBy); err != nil {
		return err
	}
	var err error
	if r.ReturnedAmount, err = nullableDecimal(amount); err != nil {
		return err
	}
	if r.NetCreditedAmount, err = nullableDecimal(net); err != nil {
		return err
	}
	if r.FeeWithheldAmount, err = nullableDecimal(fee); err != nil {
		return err
	}
	r.Residual, err = nullableDecimal(residual)
	return err
}

// nullableDecimal is a NUMERIC column that may be NULL, in canonical form ("" when NULL).
func nullableDecimal(v *string) (domain.Decimal, error) {
	if v == nil {
		return "", nil
	}
	r, err := domain.ParseAmount(*v)
	if err != nil {
		return "", err
	}
	return domain.Decimal(domain.CanonicalAmount(r)), nil
}

// reportTransferReturnInTx records BNK-07's report that the payment which settled a COMPLETED transfer came back.
// The transfer stays COMPLETED. A redelivery of the report finds the return already recorded. Anything else BNK-07
// says about a completed transfer contradicts its settlement and is refused (the consumer quarantines it).
func (s *PgStore) reportTransferReturnInTx(ctx context.Context, tx pgx.Tx, t *domain.TreasuryTransfer, gen int, f domain.PaymentFinality) (string, error) {
	if f.Status != domain.PaymentReturned {
		// A completed transfer's payment cannot be rejected or cancelled after it settled.
		return "", fmt.Errorf("%w: transfer %s, BNK-07 payment %s is %s after it settled", domain.ErrSettledTransferReversed, t.TransferID, f.PaymentID, f.Status)
	}
	if t.SettlementPaymentID == "" || f.PaymentID != t.SettlementPaymentID {
		return "", fmt.Errorf("%w: transfer %s settled with payment %q, BNK-07 reports payment %s returned", domain.ErrSettledTransferReversed, t.TransferID, t.SettlementPaymentID, f.PaymentID)
	}
	if f.ObservedAt.IsZero() || f.SourceEventID == "" {
		// The return must say when, and which event said so.
		return "", fmt.Errorf("%w: BNK-07 reported payment %s returned without a time or an event id", domain.ErrInvalidTransferTransition, f.PaymentID)
	}
	var r domain.TransferReturn
	err := scanTransferReturn(tx.QueryRow(ctx, `
		INSERT INTO treasury_transfer_returns (tenant_id, legal_entity_id, transfer_id, payment_id, payment_generation,
			reported_payment_status, finality_source, source_event_id, source_payload_hash, reported_at)
		SELECT $1::text, a.legal_entity_id, $2::uuid, $3::text, $4::int, $5::text, $6::text, $7::text, $8::text, $9::timestamptz
		  FROM bank_accounts a WHERE a.tenant_id = $1::text AND a.bank_account_id = $10::uuid
		ON CONFLICT (tenant_id, payment_id) DO NOTHING
		RETURNING `+transferReturnColumns,
		t.TenantID, t.TransferID, f.PaymentID, gen, f.Status, f.FinalitySource, f.SourceEventID, f.SourcePayloadHash, f.ObservedAt,
		t.SourceBankAccountID), &r)
	if errors.Is(err, pgx.ErrNoRows) {
		return "return-already-reported", nil
	}
	if err != nil {
		return "", fmt.Errorf("record the return of transfer %s: %w", t.TransferID, err)
	}
	if err := s.enqueueTransferReturnEvent(ctx, tx, "reported", t, &r, systemPaymentStatusActor, map[string]any{
		"return_id": r.ReturnID, "transfer_id": r.TransferID, "tenant_id": r.TenantID, "status": r.Status,
		"payment_id": r.PaymentID, "payment_generation": r.PaymentGeneration, "reported_payment_status": r.ReportedPaymentStatus,
		"finality_source": r.FinalitySource, "source_event_id": r.SourceEventID, "reported_at": r.ReportedAt,
		"transfer_status": t.Status, "transfer_amount": string(t.Amount), "currency_code": t.CurrencyCode,
	}); err != nil {
		return "", err
	}
	return "return-reported", nil
}

// lockTransferReturn reads the transfer (locked, so a transfer's returns are verified one at a time) and one of its
// returns.
func lockTransferReturn(ctx context.Context, tx pgx.Tx, tenantID, transferID, returnID string) (*domain.TreasuryTransfer, *domain.TransferReturn, error) {
	var t domain.TreasuryTransfer
	err := scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers
		WHERE transfer_id::text = $1 AND tenant_id = $2 FOR UPDATE`, transferID, tenantID), &t)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, domain.ErrTransferNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	var r domain.TransferReturn
	err = scanTransferReturn(tx.QueryRow(ctx, `SELECT `+transferReturnColumns+` FROM treasury_transfer_returns
		WHERE return_id::text = $1 AND transfer_id::text = $2 AND tenant_id = $3`, returnID, transferID, tenantID), &r)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, domain.ErrTransferReturnNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	return &t, &r, nil
}

// RecordReturnEvidence records the returned amount, value date, reference and reason, or replaces them before
// verification (each recording raises evidence_version, so a verifier verifies the recording they read).
func (s *PgStore) RecordReturnEvidence(ctx context.Context, p domain.RecordReturnEvidenceParams) (*domain.TransferReturn, error) {
	var out domain.TransferReturn
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		t, r, err := lockTransferReturn(ctx, tx, p.TenantID, p.TransferID, p.ReturnID)
		if err != nil {
			return err
		}
		if !domain.CanRecordReturnEvidence(r.Status) {
			return fmt.Errorf("%w: return %s is %s", domain.ErrInvalidReturnTransition, r.ReturnID, r.Status)
		}
		if p, err = domain.ValidateReturnEvidence(p, t, time.Now()); err != nil {
			return err
		}
		// TR-05d3: a breakdown given with the evidence is recorded (and later verified) with it; none clears any earlier
		// one, since it described evidence now replaced. Its version rises whenever it is recorded or cleared.
		var net, fee any
		bearer := ""
		if p.Breakdown != nil {
			b := *p.Breakdown
			b.EvidenceRef = p.EvidenceRef
			if b, err = domain.ValidateReturnBreakdown(b, p.ReturnedAmount); err != nil {
				return err
			}
			net, fee, bearer = string(b.NetCreditedAmount), string(b.FeeWithheldAmount), b.FeeBearer
		}
		if err := scanTransferReturn(tx.QueryRow(ctx, `
			UPDATE treasury_transfer_returns
			   SET returned_amount = $4::numeric, currency_code = $5, value_date = $6::date, evidence_ref = $7::text, reason = $8,
			       evidence_version = evidence_version + 1, evidence_recorded_by = $9::text, evidence_recorded_at = now(),
			       net_credited_amount = $10::numeric, fee_withheld_amount = $11::numeric, fee_bearer = NULLIF($12::text, ''),
			       breakdown_evidence_ref = CASE WHEN $10::numeric IS NULL THEN NULL ELSE $7::text END,
			       breakdown_recorded_by = CASE WHEN $10::numeric IS NULL THEN NULL ELSE $9::text END,
			       breakdown_recorded_at = CASE WHEN $10::numeric IS NULL THEN NULL ELSE now() END,
			       breakdown_version = breakdown_version + CASE WHEN $10::numeric IS NULL AND net_credited_amount IS NULL THEN 0 ELSE 1 END
			 WHERE return_id::text = $1 AND tenant_id = $2 AND status = 'REPORTED' AND evidence_version = $3
			RETURNING `+transferReturnColumns,
			r.ReturnID, p.TenantID, r.EvidenceVersion, string(p.ReturnedAmount), p.CurrencyCode, p.ValueDate, p.EvidenceRef, p.Reason,
			p.ActorPrincipalID, net, fee, bearer), &out); err != nil {
			return err
		}
		data := map[string]any{
			"return_id": out.ReturnID, "transfer_id": out.TransferID, "tenant_id": out.TenantID, "status": out.Status,
			"returned_amount": string(out.ReturnedAmount), "currency_code": out.CurrencyCode, "value_date": out.ValueDate,
			"evidence_ref": out.EvidenceRef, "reason": out.Reason, "evidence_version": out.EvidenceVersion,
			"evidence_recorded_by": out.EvidenceRecordedBy,
		}
		addBreakdown(data, &out)
		return s.enqueueTransferReturnEvent(ctx, tx, "evidence-recorded", t, &out, p.ActorPrincipalID, data)
	})
	if err != nil {
		return nil, transferReturnStoreErr(err)
	}
	return &out, nil
}

// VerifyTransferReturn verifies the evidence recording the verifier read: by someone other than who recorded it, and
// only while the transfer's verified returns stay within its amount. The residual is recorded with it.
func (s *PgStore) VerifyTransferReturn(ctx context.Context, p domain.VerifyReturnParams) (*domain.TransferReturn, error) {
	var out domain.TransferReturn
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		t, r, err := lockTransferReturn(ctx, tx, p.TenantID, p.TransferID, p.ReturnID)
		if err != nil {
			return err
		}
		switch {
		case !domain.CanVerifyReturn(r.Status):
			return fmt.Errorf("%w: return %s is %s", domain.ErrInvalidReturnTransition, r.ReturnID, r.Status)
		case r.EvidenceVersion == 0:
			return fmt.Errorf("%w: no evidence is recorded yet", domain.ErrInvalidReturnTransition)
		case p.EvidenceVersion != r.EvidenceVersion:
			return fmt.Errorf("%w: version %d was read, version %d is recorded", domain.ErrReturnEvidenceChanged, p.EvidenceVersion, r.EvidenceVersion)
		case p.ActorPrincipalID == r.EvidenceRecordedBy:
			return domain.ErrReturnSelfVerification
		}
		var counted domain.Decimal
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(returned_amount), 0)::text FROM treasury_transfer_returns
			WHERE tenant_id = $1 AND transfer_id::text = $2 AND return_id <> $3::uuid
			  AND status IN ('VERIFIED', 'CORRECTION_PENDING', 'RECONCILED')`, p.TenantID, t.TransferID, r.ReturnID).Scan(&counted); err != nil {
			return err
		}
		residual, err := domain.NetDecimals(t.Amount, counted, r.ReturnedAmount)
		if err != nil {
			return err
		}
		if sign, err := residual.Cmp("0"); err != nil {
			return err
		} else if sign < 0 {
			return fmt.Errorf("%w: transfer %s of %s, already returned %s, this return %s", domain.ErrReturnExceedsTransfer,
				t.TransferID, t.Amount.MoneyText(), counted.MoneyText(), r.ReturnedAmount.MoneyText())
		}
		// TR-05d3: a breakdown recorded with the evidence is verified with it.
		if err := scanTransferReturn(tx.QueryRow(ctx, `
			UPDATE treasury_transfer_returns SET status = 'VERIFIED', verified_by = $4::text, verified_at = now(), residual = $5::numeric,
			       breakdown_verified_by = CASE WHEN net_credited_amount IS NULL THEN NULL ELSE $4::text END,
			       breakdown_verified_at = CASE WHEN net_credited_amount IS NULL THEN NULL ELSE now() END
			 WHERE return_id::text = $1 AND tenant_id = $2 AND status = 'REPORTED' AND evidence_version = $3
			RETURNING `+transferReturnColumns,
			r.ReturnID, p.TenantID, p.EvidenceVersion, p.ActorPrincipalID, string(residual)), &out); err != nil {
			return err
		}
		data := map[string]any{
			"return_id": out.ReturnID, "transfer_id": out.TransferID, "tenant_id": out.TenantID, "status": out.Status,
			"returned_amount": string(out.ReturnedAmount), "currency_code": out.CurrencyCode, "value_date": out.ValueDate,
			"evidence_ref": out.EvidenceRef, "evidence_version": out.EvidenceVersion, "evidence_recorded_by": out.EvidenceRecordedBy,
			"verified_by": *out.VerifiedBy, "residual": string(out.Residual), "transfer_amount": string(t.Amount),
		}
		addBreakdown(data, &out)
		return s.enqueueTransferReturnEvent(ctx, tx, "verified", t, &out, p.ActorPrincipalID, data)
	})
	if err != nil {
		return nil, transferReturnStoreErr(err)
	}
	return &out, nil
}

// DisputeTransferReturn records that the report or its evidence is contested. A disputed return no longer counts
// against the transfer.
func (s *PgStore) DisputeTransferReturn(ctx context.Context, p domain.DisputeReturnParams) (*domain.TransferReturn, error) {
	var out domain.TransferReturn
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		t, r, err := lockTransferReturn(ctx, tx, p.TenantID, p.TransferID, p.ReturnID)
		if err != nil {
			return err
		}
		if !domain.CanDisputeReturn(r.Status) {
			return fmt.Errorf("%w: return %s is %s", domain.ErrInvalidReturnTransition, r.ReturnID, r.Status)
		}
		if err := scanTransferReturn(tx.QueryRow(ctx, `
			UPDATE treasury_transfer_returns SET status = 'DISPUTED', dispute_reason = $4, disputed_by = $5, disputed_at = now()
			 WHERE return_id::text = $1 AND tenant_id = $2 AND status = $3
			RETURNING `+transferReturnColumns,
			r.ReturnID, p.TenantID, r.Status, p.Reason, p.ActorPrincipalID), &out); err != nil {
			return err
		}
		return s.enqueueTransferReturnEvent(ctx, tx, "disputed", t, &out, p.ActorPrincipalID, map[string]any{
			"return_id": out.ReturnID, "transfer_id": out.TransferID, "tenant_id": out.TenantID, "status": out.Status,
			"previous_status": r.Status, "dispute_reason": out.DisputeReason, "disputed_by": *out.DisputedBy,
		})
	})
	if err != nil {
		return nil, transferReturnStoreErr(err)
	}
	return &out, nil
}

// ListTransferReturns is a transfer's original completion, its returns, and its net economic position.
func (s *PgStore) ListTransferReturns(ctx context.Context, tenantID, transferID string) (*domain.TransferReturns, error) {
	var out *domain.TransferReturns
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var t domain.TreasuryTransfer
		err := scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers
			WHERE transfer_id::text = $1 AND tenant_id = $2`, transferID, tenantID), &t)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrTransferNotFound
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+transferReturnColumns+` FROM treasury_transfer_returns
			WHERE tenant_id = $1 AND transfer_id::text = $2 ORDER BY reported_at, return_id`, tenantID, transferID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var returns []domain.TransferReturn
		for rows.Next() {
			var r domain.TransferReturn
			if err := scanTransferReturn(rows, &r); err != nil {
				return err
			}
			returns = append(returns, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out, err = domain.SummarizeTransferReturns(&t, returns)
		return err
	})
	if err != nil {
		return nil, transferReturnStoreErr(err)
	}
	return out, nil
}

func transferReturnStoreErr(err error) error {
	for _, sentinel := range []error{domain.ErrTransferNotFound, domain.ErrTransferReturnNotFound, domain.ErrInvalidReturnTransition,
		domain.ErrReturnSelfVerification, domain.ErrReturnEvidenceChanged, domain.ErrReturnExceedsTransfer,
		domain.ErrReturnCurrencyMismatch, domain.ErrInvalidReturnEvidence,
		domain.ErrInvalidReturnBreakdown, domain.ErrReturnBreakdownMismatch, domain.ErrReturnBreakdownChanged,
		domain.ErrReturnCorrectionConflict} {
		if errors.Is(err, sentinel) {
			return err
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// The guarded UPDATE matched nothing: the return moved on between the read and the write.
		return fmt.Errorf("%w: the return changed concurrently", domain.ErrInvalidReturnTransition)
	}
	return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
}

// enqueueTransferReturnEvent builds and enqueues a transfer-return.* event, correlated with its transfer.
func (s *PgStore) enqueueTransferReturnEvent(ctx context.Context, tx pgx.Tx, fact string, t *domain.TreasuryTransfer, r *domain.TransferReturn, actorID string, data map[string]any) error {
	correlationID := t.CorrelationID
	if correlationID == "" {
		correlationID = t.TransferID
	}
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.treasury.transfer-return." + fact,
		Service:         "treasury-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        r.TenantID,
		LegalEntityID:   r.LegalEntityID,
		AggregateType:   "transfer-return",
		AggregateID:     r.ReturnID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build transfer-return.%s event: %w", fact, err)
	}
	return outbox.Enqueue(ctx, tx, env)
}
