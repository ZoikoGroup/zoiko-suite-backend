-- Record-only legal-hold check on dispute withdrawal (round 2: retention-registry-svc is the hold authority).
--
-- withdrawal_legal_hold_check holds what the hold authority answered when the case was withdrawn: HELD, NOT_HELD,
-- UNAVAILABLE (lookup failed) or NOT_CONNECTED (no hold source configured). NULL means the case was not withdrawn, or was
-- withdrawn before this migration (reported as NOT_CONNECTED by the service). It is a RECORD: it never blocks a withdrawal.
-- The guard makes the recorded answer immutable once set.
-- Deploy this migration BEFORE the code that reads it.
BEGIN;

ALTER TABLE obligation_disputes ADD COLUMN IF NOT EXISTS withdrawal_legal_hold_check TEXT;
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS obligation_disputes_withdrawal_hold_check_ck;
ALTER TABLE obligation_disputes ADD CONSTRAINT obligation_disputes_withdrawal_hold_check_ck CHECK (
    withdrawal_legal_hold_check IS NULL
    OR (status = 'WITHDRAWN' AND withdrawal_legal_hold_check IN ('HELD','NOT_HELD','UNAVAILABLE','NOT_CONNECTED')));

-- Guard of the case row: the 000012 guard, plus an immutable withdrawal hold check.
CREATE OR REPLACE FUNCTION obligation_disputes_guard() RETURNS trigger AS $$
DECLARE
    recon TEXT[] := ARRAY['reconciliation_status','reconciliation_note','reconciled_by','reconciled_at','quarantine_reconciliation_id','updated_at','row_version'];
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'obligation_disputes rows are never deleted';
    END IF;
    IF OLD.status IN ('RESOLVED','WITHDRAWN') THEN
        -- The only change a closed case ever takes: a quarantined case is marked RECONCILED by an approved reconciliation.
        -- Nothing but the reconciliation columns, the version and updated_at may differ.
        IF OLD.reconciliation_status = 'QUARANTINED' AND NEW.reconciliation_status = 'RECONCILED'
           AND OLD.quarantine_reconciliation_id IS NULL AND NEW.quarantine_reconciliation_id IS NOT NULL
           AND NEW.status = OLD.status AND NEW.outcome_code IS NOT DISTINCT FROM OLD.outcome_code
           AND (to_jsonb(NEW) - recon) = (to_jsonb(OLD) - recon)
           AND EXISTS (SELECT 1 FROM obligation_dispute_quarantine_reconciliations r
                        WHERE r.tenant_id = OLD.tenant_id AND r.reconciliation_id = NEW.quarantine_reconciliation_id
                          AND r.dispute_id = OLD.dispute_id AND r.status = 'APPROVED') THEN
            NEW.row_version = OLD.row_version + 1;
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'a closed obligation dispute cannot change';
    END IF;
    IF NEW.status <> OLD.status AND NOT (
           (OLD.status = 'OPEN'      AND NEW.status IN ('IN_REVIEW','WITHDRAWN'))
        OR (OLD.status = 'IN_REVIEW' AND NEW.status IN ('ESCALATED','RESOLVED','WITHDRAWN'))
        OR (OLD.status = 'ESCALATED' AND NEW.status IN ('RESOLVED','WITHDRAWN'))) THEN
        RAISE EXCEPTION 'illegal obligation dispute transition % -> %', OLD.status, NEW.status;
    END IF;
    IF NEW.dispute_id <> OLD.dispute_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.obligation_id <> OLD.obligation_id
       OR NEW.raised_by <> OLD.raised_by OR NEW.reason <> OLD.reason OR NEW.raised_at <> OLD.raised_at
       OR NEW.disputed_scope <> OLD.disputed_scope OR NEW.legacy_origin <> OLD.legacy_origin
       OR NEW.decision_model <> OLD.decision_model
       OR NEW.obligation_revision IS DISTINCT FROM OLD.obligation_revision
       OR NEW.obligation_status_at_raise IS DISTINCT FROM OLD.obligation_status_at_raise
       OR NEW.breach_snapshot IS DISTINCT FROM OLD.breach_snapshot
       OR NEW.originator_subject IS DISTINCT FROM OLD.originator_subject THEN
        RAISE EXCEPTION 'the facts of a raised obligation dispute cannot change';
    END IF;
    IF NEW.quarantine_reconciliation_id IS DISTINCT FROM OLD.quarantine_reconciliation_id THEN
        RAISE EXCEPTION 'only the quarantine reconciliation of a closed case sets quarantine_reconciliation_id';
    END IF;
    IF OLD.override_at IS NOT NULL AND (NEW.override_at IS DISTINCT FROM OLD.override_at
       OR NEW.override_revised_due_date IS DISTINCT FROM OLD.override_revised_due_date
       OR NEW.override_authority IS DISTINCT FROM OLD.override_authority) THEN
        RAISE EXCEPTION 'a recorded deadline override cannot change';
    END IF;
    IF OLD.withdrawal_legal_hold_check IS NOT NULL AND NEW.withdrawal_legal_hold_check IS DISTINCT FROM OLD.withdrawal_legal_hold_check THEN
        RAISE EXCEPTION 'the recorded legal hold check of a withdrawal cannot change';
    END IF;
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMIT;
