-- Down for 000012. Refused whenever it would lose a reconciliation record or leave a case in a state 000010 cannot describe.
BEGIN;

DO $$
DECLARE n BIGINT;
BEGIN
    SELECT count(*) INTO n FROM obligation_dispute_quarantine_reconciliations;
    IF n > 0 THEN
        RAISE EXCEPTION '000012 down refused: % quarantine reconciliation record(s) would be lost', n;
    END IF;
    SELECT count(*) INTO n FROM obligation_disputes WHERE quarantine_reconciliation_id IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION '000012 down refused: % case(s) were reconciled by a quarantine reconciliation', n;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS trg_obligation_dispute_quarantine_guard ON obligation_dispute_quarantine;
DROP FUNCTION IF EXISTS obligation_dispute_quarantine_guard();

DROP TABLE IF EXISTS obligation_dispute_quarantine_reconciliations;
DROP FUNCTION IF EXISTS obligation_dispute_qrec_guard();

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_quarantine_reconciliation;
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_state_outcome;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_state_outcome CHECK (
       (status IN ('OPEN','IN_REVIEW','ESCALATED') AND outcome_code IS NULL)
    OR (status = 'WITHDRAWN' AND (COALESCE(outcome_code, '') = 'WITHDRAWN' OR reconciliation_status = 'QUARANTINED'))
    OR (status = 'RESOLVED' AND (COALESCE(outcome_code, '') IN ('UPHELD','REJECTED','PARTIALLY_UPHELD','SETTLED')
         OR ((legacy_origin OR reconciliation_status = 'QUARANTINED') AND (outcome_code IS NULL OR outcome_code = 'WITHDRAWN')))));

-- The 000010 guard (the column is still present while it is replaced, then dropped).
CREATE OR REPLACE FUNCTION obligation_disputes_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'obligation_disputes rows are never deleted';
    END IF;
    IF OLD.status IN ('RESOLVED','WITHDRAWN') THEN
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
    IF OLD.override_at IS NOT NULL AND (NEW.override_at IS DISTINCT FROM OLD.override_at
       OR NEW.override_revised_due_date IS DISTINCT FROM OLD.override_revised_due_date
       OR NEW.override_authority IS DISTINCT FROM OLD.override_authority) THEN
        RAISE EXCEPTION 'a recorded deadline override cannot change';
    END IF;
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE obligation_disputes DROP COLUMN IF EXISTS quarantine_reconciliation_id;

COMMIT;
