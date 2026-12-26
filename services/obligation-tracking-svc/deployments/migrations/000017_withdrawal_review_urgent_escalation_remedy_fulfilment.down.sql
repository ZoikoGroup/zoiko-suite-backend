-- 000017 down. It REFUSES while any withdrawal review, remedy fulfilment record or urgent escalation exists: those are
-- legal records and dropping them silently would lose evidence of what was decided and done. (A rollback after use needs
-- an explicit, reviewed data decision.) On an unused schema it restores the 000016 shape. Recorded NOT_CONFIGURED hold
-- checks (not a 000016 value) are rewritten to NOT_CONNECTED, the closest 000016 value, with the case guard lifted for
-- that statement only (as 000010 and 000016 do).
BEGIN;

DO $$
DECLARE
    n BIGINT;
BEGIN
    -- each check is skipped when its object is already gone, so a repeated down is a no-op
    IF to_regclass('obligation_dispute_withdrawal_reviews') IS NOT NULL THEN
        EXECUTE 'SELECT count(*) FROM obligation_dispute_withdrawal_reviews' INTO n;
        IF n > 0 THEN RAISE EXCEPTION '000017 down refused: withdrawal reviews exist and would be lost'; END IF;
    END IF;
    IF to_regclass('obligation_dispute_remedy_fulfilments') IS NOT NULL THEN
        EXECUTE 'SELECT count(*) FROM obligation_dispute_remedy_fulfilments' INTO n;
        IF n > 0 THEN RAISE EXCEPTION '000017 down refused: remedy fulfilments exist and would be lost'; END IF;
    END IF;
    IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'obligation_disputes' AND column_name = 'escalation_urgent') THEN
        EXECUTE 'SELECT count(*) FROM obligation_disputes WHERE escalation_urgent' INTO n;
        IF n > 0 THEN RAISE EXCEPTION '000017 down refused: urgent escalations exist and would be lost'; END IF;
    END IF;
END $$;

DROP POLICY IF EXISTS legal_containment_switches_overdue_scan ON legal_containment_switches;
DROP POLICY IF EXISTS legal_tenant_containment_overdue_scan ON legal_tenant_containment;

DROP TABLE IF EXISTS obligation_dispute_withdrawal_reviews;
DROP FUNCTION IF EXISTS obligation_dispute_withdrawal_reviews_guard();
DROP TABLE IF EXISTS obligation_dispute_remedy_fulfilments;
DROP FUNCTION IF EXISTS obligation_dispute_remedy_fulfilments_guard();

-- The 000016 guard (it does not know the urgent flag or the review table).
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

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS obligation_disputes_urgent_ck;
ALTER TABLE obligation_disputes DROP COLUMN IF EXISTS escalation_urgent;

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS obligation_disputes_withdrawal_hold_check_ck;
ALTER TABLE obligation_disputes NO FORCE ROW LEVEL SECURITY;
ALTER TABLE obligation_disputes DISABLE TRIGGER trg_obligation_disputes_guard;
UPDATE obligation_disputes SET withdrawal_legal_hold_check = 'NOT_CONNECTED' WHERE withdrawal_legal_hold_check = 'NOT_CONFIGURED';
ALTER TABLE obligation_disputes ENABLE TRIGGER trg_obligation_disputes_guard;
ALTER TABLE obligation_disputes FORCE ROW LEVEL SECURITY;
ALTER TABLE obligation_disputes ADD CONSTRAINT obligation_disputes_withdrawal_hold_check_ck CHECK (
    withdrawal_legal_hold_check IS NULL
    OR (status = 'WITHDRAWN' AND withdrawal_legal_hold_check IN ('HELD','NOT_HELD','UNAVAILABLE','NOT_CONNECTED')));

COMMIT;
