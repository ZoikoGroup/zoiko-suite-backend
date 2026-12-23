-- Migration 000035: a verified transfer return becomes its accounting correction (tracker TR-05d3; CTO directive
-- ZS-FIN-CTO-003 Q8-Q11; SPEC_DEVIATIONS B47).
--
-- 1. The fee breakdown. returned_amount is the gross amount that came back. Q9: "no assumption that credited net amount
--    is gross return ... If only net 390 is known, do not infer 400/10." So the net amount the bank credited, the fee it
--    withheld (0 stated explicitly, never assumed) and who bears that fee are recorded as evidence, and the database
--    holds gross = net + fee. The breakdown is recorded with the evidence (and verified with it), or, for a return
--    verified before this migration, recorded afterwards by one person and verified by another.
-- 2. The correction's progress: the general-ledger correction journal and the intercompany correction, each recorded
--    once; every attempt (who, when, and why it is still pending); and who reconciled the return. A return that cannot
--    be corrected yet stays CORRECTION_PENDING with a reason, so it shows in the recovery queue.

-- The table has forced RLS; the backfill below is the migration's own and runs without it.
ALTER TABLE treasury_transfer_returns NO FORCE ROW LEVEL SECURITY;

DO $$
BEGIN
    -- Nothing could set RECONCILED before this migration; a row that did was written by hand and has no record of a
    -- correction. Refused rather than given an invented one.
    IF EXISTS (SELECT 1 FROM treasury_transfer_returns WHERE status = 'RECONCILED') THEN
        RAISE EXCEPTION '000035 refused: a transfer return is RECONCILED without a recorded correction; review it first';
    END IF;
END $$;

ALTER TABLE treasury_transfer_returns
    ADD COLUMN net_credited_amount        NUMERIC(20, 4),
    ADD COLUMN fee_withheld_amount        NUMERIC(20, 4),
    ADD COLUMN fee_bearer                 VARCHAR(16),
    ADD COLUMN breakdown_evidence_ref     VARCHAR(255),
    ADD COLUMN breakdown_version          INT NOT NULL DEFAULT 0,
    ADD COLUMN breakdown_recorded_by      VARCHAR(128),
    ADD COLUMN breakdown_recorded_at      TIMESTAMPTZ,
    ADD COLUMN breakdown_verified_by      VARCHAR(128),
    ADD COLUMN breakdown_verified_at      TIMESTAMPTZ,
    ADD COLUMN correction_journal_id      VARCHAR(64),
    ADD COLUMN intercompany_correction_id VARCHAR(64),
    ADD COLUMN correction_pending_reason  VARCHAR(32),
    ADD COLUMN correction_pending_detail  TEXT,
    ADD COLUMN correction_attempts        INT NOT NULL DEFAULT 0,
    ADD COLUMN correction_attempted_by    VARCHAR(128),
    ADD COLUMN correction_attempted_at    TIMESTAMPTZ,
    ADD COLUMN reconciled_by              VARCHAR(128),
    ADD COLUMN reconciled_at              TIMESTAMPTZ;

-- A return left CORRECTION_PENDING by hand before this has no breakdown: that is its reason.
UPDATE treasury_transfer_returns SET correction_pending_reason = 'BREAKDOWN_MISSING',
       correction_pending_detail = 'pending before migration 000035; the fee breakdown is not recorded'
 WHERE status = 'CORRECTION_PENDING';

ALTER TABLE treasury_transfer_returns
    -- gross = net + fee; the net is real cash (a return with nothing credited is not a cash movement); a fee names its
    -- bearer; the breakdown names its evidence and recorder; a verification names its verifier and time.
    ADD CONSTRAINT transfer_return_breakdown_whole CHECK (
        (net_credited_amount IS NULL AND fee_withheld_amount IS NULL AND fee_bearer IS NULL AND breakdown_evidence_ref IS NULL
            AND breakdown_recorded_by IS NULL AND breakdown_recorded_at IS NULL
            AND breakdown_verified_by IS NULL AND breakdown_verified_at IS NULL)
        OR (net_credited_amount > 0 AND fee_withheld_amount >= 0 AND returned_amount IS NOT NULL
            AND net_credited_amount + fee_withheld_amount = returned_amount
            AND (fee_withheld_amount > 0) = (fee_bearer IS NOT NULL)
            AND btrim(breakdown_evidence_ref) <> '' AND btrim(breakdown_recorded_by) <> '' AND breakdown_recorded_at IS NOT NULL
            AND (breakdown_verified_by IS NULL) = (breakdown_verified_at IS NULL))),
    ADD CONSTRAINT transfer_return_fee_bearer_known CHECK (fee_bearer IS NULL OR fee_bearer IN ('PAYER', 'RECEIVER')),
    ADD CONSTRAINT transfer_return_breakdown_independent CHECK (breakdown_verified_by IS NULL OR breakdown_verified_by <> breakdown_recorded_by),
    ADD CONSTRAINT transfer_return_breakdown_verified_after CHECK (breakdown_verified_by IS NULL OR status <> 'REPORTED'),
    ADD CONSTRAINT transfer_return_correction_pending CHECK (
        (status = 'CORRECTION_PENDING') = (correction_pending_reason IS NOT NULL)
        AND (correction_pending_reason IS NULL OR correction_pending_reason IN (
            'BREAKDOWN_MISSING', 'FEE_BEARER_NOT_SUPPORTED', 'FEE_WITHOUT_JOURNAL', 'NO_ORIGINAL_JOURNAL',
            'ORIGINAL_UNRECOGNISED', 'PERIOD_CLOSED', 'PERIOD_UNAVAILABLE', 'MAPPING_MISSING', 'GL_REFUSED',
            'GL_UNAVAILABLE', 'IC_REFUSED', 'IC_UNAVAILABLE'))),
    ADD CONSTRAINT transfer_return_correction_attempt CHECK (
        correction_attempts >= 0
        AND (correction_attempts = 0) = (correction_attempted_by IS NULL)
        AND (correction_attempted_by IS NULL) = (correction_attempted_at IS NULL)
        AND (correction_attempted_by IS NULL OR btrim(correction_attempted_by) <> '')),
    ADD CONSTRAINT transfer_return_correction_ids CHECK (
        (correction_journal_id IS NULL OR btrim(correction_journal_id) <> '')
        AND (intercompany_correction_id IS NULL OR (btrim(intercompany_correction_id) <> '' AND correction_journal_id IS NOT NULL))),
    ADD CONSTRAINT transfer_return_reconciled CHECK (
        (status = 'RECONCILED') = (reconciled_by IS NOT NULL)
        AND (reconciled_by IS NULL) = (reconciled_at IS NULL)
        AND (status <> 'RECONCILED' OR (breakdown_verified_by IS NOT NULL AND correction_attempts >= 1)));

CREATE INDEX idx_transfer_returns_correction_pending ON treasury_transfer_returns (tenant_id, legal_entity_id, correction_attempted_at)
    WHERE status = 'CORRECTION_PENDING';

-- The rules of 000031, and the breakdown and correction rules, hold for any writer.
CREATE OR REPLACE FUNCTION guard_treasury_transfer_return() RETURNS TRIGGER AS $$
DECLARE
    t RECORD;
    entity VARCHAR(255);
    counted NUMERIC;
    breakdown_changed BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'treasury_transfer_returns rows are never deleted';
    END IF;
    -- Lock the transfer: verifications of one transfer's returns are serialised, so their sum cannot pass its amount.
    SELECT tenant_id, status, amount, currency_code, settlement_payment_id, payment_generation, source_bank_account_id,
           is_cross_entity, source_journal_id, intercompany_entry_id INTO t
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
        IF NEW.status <> 'REPORTED' OR NEW.evidence_version <> 0 OR NEW.breakdown_version <> 0 OR NEW.net_credited_amount IS NOT NULL
           OR NEW.correction_attempts <> 0 OR NEW.correction_journal_id IS NOT NULL OR NEW.intercompany_correction_id IS NOT NULL THEN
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

    -- The fee breakdown (000035). Recorded with the evidence while REPORTED (both versions raised together, so the
    -- verifier of the evidence version verifies the breakdown too), or, once verified, until the breakdown itself is
    -- verified.
    breakdown_changed := (NEW.net_credited_amount, NEW.fee_withheld_amount, NEW.fee_bearer, NEW.breakdown_evidence_ref,
        NEW.breakdown_version, NEW.breakdown_recorded_by, NEW.breakdown_recorded_at)
        IS DISTINCT FROM (OLD.net_credited_amount, OLD.fee_withheld_amount, OLD.fee_bearer, OLD.breakdown_evidence_ref,
        OLD.breakdown_version, OLD.breakdown_recorded_by, OLD.breakdown_recorded_at);
    IF breakdown_changed AND NOT (
        NEW.breakdown_version = OLD.breakdown_version + 1
        AND ((OLD.status = 'REPORTED' AND NEW.status = 'REPORTED' AND NEW.evidence_version = OLD.evidence_version + 1)
             OR (OLD.status IN ('VERIFIED', 'CORRECTION_PENDING') AND NEW.status = OLD.status
                 AND OLD.breakdown_verified_by IS NULL AND NEW.net_credited_amount IS NOT NULL))) THEN
        RAISE EXCEPTION 'a return''s fee breakdown is recorded with its evidence, or after verification until the breakdown is verified, by raising its version by one';
    END IF;
    IF (NEW.breakdown_verified_by, NEW.breakdown_verified_at) IS DISTINCT FROM (OLD.breakdown_verified_by, OLD.breakdown_verified_at)
       AND NOT (OLD.breakdown_verified_by IS NULL AND NOT breakdown_changed
                AND ((OLD.status = 'REPORTED' AND NEW.status = 'VERIFIED' AND NEW.breakdown_verified_by = NEW.verified_by)
                     OR (OLD.status IN ('VERIFIED', 'CORRECTION_PENDING') AND NEW.status = OLD.status))) THEN
        RAISE EXCEPTION 'a return''s fee breakdown is verified once, as it was recorded';
    END IF;
    IF OLD.status = 'REPORTED' AND NEW.status = 'VERIFIED' AND NEW.net_credited_amount IS NOT NULL
       AND NEW.breakdown_verified_by IS DISTINCT FROM NEW.verified_by THEN
        RAISE EXCEPTION 'a return''s fee breakdown recorded with its evidence is verified with it';
    END IF;

    -- The correction (000035). Every attempt raises the count by one and records who, when and, while pending, why.
    IF (NEW.correction_attempts, NEW.correction_attempted_by, NEW.correction_attempted_at, NEW.correction_pending_reason,
        NEW.correction_pending_detail, NEW.correction_journal_id, NEW.intercompany_correction_id, NEW.reconciled_by, NEW.reconciled_at)
       IS DISTINCT FROM
       (OLD.correction_attempts, OLD.correction_attempted_by, OLD.correction_attempted_at, OLD.correction_pending_reason,
        OLD.correction_pending_detail, OLD.correction_journal_id, OLD.intercompany_correction_id, OLD.reconciled_by, OLD.reconciled_at) THEN
        IF NOT (OLD.status IN ('VERIFIED', 'CORRECTION_PENDING') AND NEW.status IN ('CORRECTION_PENDING', 'RECONCILED')
                AND NEW.correction_attempts = OLD.correction_attempts + 1 AND NOT breakdown_changed) THEN
            RAISE EXCEPTION 'a correction attempt is recorded on a verified return by raising its count by one';
        END IF;
        IF (OLD.correction_journal_id IS NOT NULL AND NEW.correction_journal_id IS DISTINCT FROM OLD.correction_journal_id)
           OR (OLD.intercompany_correction_id IS NOT NULL AND NEW.intercompany_correction_id IS DISTINCT FROM OLD.intercompany_correction_id) THEN
            RAISE EXCEPTION 'a return''s correction journal and intercompany correction are recorded once';
        END IF;
        IF NEW.correction_journal_id IS NOT NULL AND NOT t.is_cross_entity THEN
            RAISE EXCEPTION 'a same-entity transfer posted no journal, so its return has no correction journal';
        END IF;
    END IF;
    IF NEW.status = 'RECONCILED' AND OLD.status <> 'RECONCILED' THEN
        IF NEW.reconciled_by IS DISTINCT FROM NEW.correction_attempted_by THEN
            RAISE EXCEPTION 'a return is reconciled by the attempt that corrected it';
        END IF;
        IF NEW.fee_withheld_amount > 0 AND NEW.fee_bearer IS DISTINCT FROM 'PAYER' THEN
            RAISE EXCEPTION 'only a fee the paying entity bears is posted; another bearer stays CORRECTION_PENDING';
        END IF;
        IF t.is_cross_entity AND (NEW.correction_journal_id IS NULL OR NEW.intercompany_correction_id IS NULL) THEN
            RAISE EXCEPTION 'a cross-entity return is reconciled only with its correction journal and intercompany correction';
        END IF;
        IF NOT t.is_cross_entity AND NEW.fee_withheld_amount > 0 THEN
            RAISE EXCEPTION 'a same-entity return with a fee has no journal to correct and stays CORRECTION_PENDING';
        END IF;
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END $$ LANGUAGE plpgsql;

ALTER TABLE treasury_transfer_returns FORCE ROW LEVEL SECURITY;
