-- Reverting 000035 would destroy recorded fee breakdowns and the record of every correction attempt, and would leave
-- reconciled returns without the journal that reconciled them. Refused once any is recorded; without one, the columns
-- are dropped and the 000031 rules are restored.
ALTER TABLE treasury_transfer_returns NO FORCE ROW LEVEL SECURITY;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_transfer_returns
                WHERE breakdown_version <> 0 OR net_credited_amount IS NOT NULL OR correction_attempts <> 0
                   OR correction_journal_id IS NOT NULL OR intercompany_correction_id IS NOT NULL OR status = 'RECONCILED'
                   OR (correction_pending_reason IS NOT NULL AND correction_pending_reason <> 'BREAKDOWN_MISSING')) THEN
        RAISE EXCEPTION '000035 down refused: fee breakdowns or return corrections are recorded';
    END IF;
END $$;

DROP INDEX idx_transfer_returns_correction_pending;

ALTER TABLE treasury_transfer_returns
    DROP CONSTRAINT transfer_return_breakdown_whole,
    DROP CONSTRAINT transfer_return_fee_bearer_known,
    DROP CONSTRAINT transfer_return_breakdown_independent,
    DROP CONSTRAINT transfer_return_breakdown_verified_after,
    DROP CONSTRAINT transfer_return_correction_pending,
    DROP CONSTRAINT transfer_return_correction_attempt,
    DROP CONSTRAINT transfer_return_correction_ids,
    DROP CONSTRAINT transfer_return_reconciled,
    DROP COLUMN net_credited_amount,
    DROP COLUMN fee_withheld_amount,
    DROP COLUMN fee_bearer,
    DROP COLUMN breakdown_evidence_ref,
    DROP COLUMN breakdown_version,
    DROP COLUMN breakdown_recorded_by,
    DROP COLUMN breakdown_recorded_at,
    DROP COLUMN breakdown_verified_by,
    DROP COLUMN breakdown_verified_at,
    DROP COLUMN correction_journal_id,
    DROP COLUMN intercompany_correction_id,
    DROP COLUMN correction_pending_reason,
    DROP COLUMN correction_pending_detail,
    DROP COLUMN correction_attempts,
    DROP COLUMN correction_attempted_by,
    DROP COLUMN correction_attempted_at,
    DROP COLUMN reconciled_by,
    DROP COLUMN reconciled_at;

-- The 000031 guard, as it was.
CREATE OR REPLACE FUNCTION guard_treasury_transfer_return() RETURNS TRIGGER AS $$
DECLARE
    t RECORD;
    entity VARCHAR(255);
    counted NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'treasury_transfer_returns rows are never deleted';
    END IF;
    -- Lock the transfer: verifications of one transfer's returns are serialised, so their sum cannot pass its amount.
    SELECT tenant_id, status, amount, currency_code, settlement_payment_id, payment_generation, source_bank_account_id INTO t
      FROM treasury_transfers WHERE transfer_id = NEW.transfer_id FOR UPDATE;
    IF TG_OP = 'INSERT' THEN
        SELECT legal_entity_id INTO entity FROM bank_accounts WHERE bank_account_id = t.source_bank_account_id AND tenant_id = t.tenant_id;
        IF t.tenant_id IS DISTINCT FROM NEW.tenant_id OR entity IS DISTINCT FROM NEW.legal_entity_id THEN
            RAISE EXCEPTION 'a transfer return belongs to its transfer''s tenant and paying entity';
        END IF;
        IF t.status <> 'COMPLETED' THEN
            RAISE EXCEPTION 'only a COMPLETED transfer has a return aggregate (transfer is %)', t.status;
        END IF;
        IF t.settlement_payment_id = '' OR NEW.payment_id <> t.settlement_payment_id OR NEW.payment_generation <> t.payment_generation THEN
            RAISE EXCEPTION 'a transfer return is of the payment that settled the transfer';
        END IF;
        IF NEW.status <> 'REPORTED' OR NEW.evidence_version <> 0 THEN
            RAISE EXCEPTION 'a transfer return starts REPORTED without evidence';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.return_id, NEW.tenant_id, NEW.legal_entity_id, NEW.transfer_id, NEW.payment_id, NEW.payment_generation,
        NEW.reported_payment_status, NEW.finality_source, NEW.source_event_id, NEW.source_payload_hash, NEW.reported_at, NEW.created_at)
       IS DISTINCT FROM
       (OLD.return_id, OLD.tenant_id, OLD.legal_entity_id, OLD.transfer_id, OLD.payment_id, OLD.payment_generation,
        OLD.reported_payment_status, OLD.finality_source, OLD.source_event_id, OLD.source_payload_hash, OLD.reported_at, OLD.created_at) THEN
        RAISE EXCEPTION 'what BNK-07 reported about a transfer return never changes';
    END IF;
    IF NOT (
        NEW.status = OLD.status
        OR (OLD.status = 'REPORTED' AND NEW.status IN ('VERIFIED', 'DISPUTED'))
        OR (OLD.status = 'VERIFIED' AND NEW.status IN ('CORRECTION_PENDING', 'RECONCILED', 'DISPUTED'))
        OR (OLD.status = 'CORRECTION_PENDING' AND NEW.status = 'RECONCILED')) THEN
        RAISE EXCEPTION 'a transfer return cannot go from % to %', OLD.status, NEW.status;
    END IF;
    IF OLD.status IN ('RECONCILED', 'DISPUTED') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'transfer return % is % and can no longer change', OLD.return_id, OLD.status;
    END IF;
    IF (NEW.returned_amount, NEW.currency_code, NEW.value_date, NEW.evidence_ref, NEW.reason, NEW.evidence_version,
        NEW.evidence_recorded_by, NEW.evidence_recorded_at)
       IS DISTINCT FROM
       (OLD.returned_amount, OLD.currency_code, OLD.value_date, OLD.evidence_ref, OLD.reason, OLD.evidence_version,
        OLD.evidence_recorded_by, OLD.evidence_recorded_at) THEN
        IF OLD.status <> 'REPORTED' OR NEW.status <> 'REPORTED' OR NEW.evidence_version <> OLD.evidence_version + 1 THEN
            RAISE EXCEPTION 'a return''s evidence is recorded only while REPORTED, by raising its version by one';
        END IF;
        IF NEW.currency_code IS DISTINCT FROM t.currency_code THEN
            RAISE EXCEPTION 'a return is recorded in its transfer''s currency';
        END IF;
    END IF;
    IF (NEW.verified_by, NEW.verified_at, NEW.residual) IS DISTINCT FROM (OLD.verified_by, OLD.verified_at, OLD.residual)
       AND NOT (OLD.status = 'REPORTED' AND NEW.status = 'VERIFIED') THEN
        RAISE EXCEPTION 'a return''s verification is recorded once, when it is verified';
    END IF;
    IF OLD.status = 'REPORTED' AND NEW.status = 'VERIFIED' THEN
        SELECT COALESCE(sum(returned_amount), 0) INTO counted FROM treasury_transfer_returns
         WHERE transfer_id = NEW.transfer_id AND return_id <> NEW.return_id
           AND status IN ('VERIFIED', 'CORRECTION_PENDING', 'RECONCILED');
        IF NEW.residual IS DISTINCT FROM t.amount - counted - NEW.returned_amount THEN
            RAISE EXCEPTION 'a verified return''s residual is the transfer amount less every verified return'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_return_residual_derived';
        END IF;
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END $$ LANGUAGE plpgsql;

ALTER TABLE treasury_transfer_returns FORCE ROW LEVEL SECURITY;
