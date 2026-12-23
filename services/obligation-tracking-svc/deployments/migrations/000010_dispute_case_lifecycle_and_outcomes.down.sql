-- Down for 000010. Refused whenever it would lose data: successor decisions, quarantined rows, or any Q8 decision field.
-- State names map back losslessly (OPEN -> RAISED, IN_REVIEW -> UNDER_REVIEW).
BEGIN;

DO $$
DECLARE n BIGINT;
BEGIN
    SELECT count(*) INTO n FROM obligation_dispute_successors;
    IF n > 0 THEN
        RAISE EXCEPTION '000010 down refused: % successor decision(s) would be lost', n;
    END IF;
    SELECT count(*) INTO n FROM obligation_dispute_quarantine;
    IF n > 0 THEN
        RAISE EXCEPTION '000010 down refused: % quarantined dispute row(s) would lose their reconciliation record', n;
    END IF;
    SELECT count(*) INTO n FROM obligation_disputes WHERE reconciliation_status = 'QUARANTINED';
    IF n > 0 THEN
        RAISE EXCEPTION '000010 down refused: % dispute(s) are flagged QUARANTINED', n;
    END IF;
    SELECT count(*) INTO n FROM obligation_disputes
     WHERE decision_date IS NOT NULL OR effective_date IS NOT NULL
        OR jsonb_array_length(scope_items) > 0 OR jsonb_array_length(resolution_evidence_refs) > 0;
    IF n > 0 THEN
        RAISE EXCEPTION '000010 down refused: % dispute(s) carry decision dates, itemised scope or decision evidence that would be lost', n;
    END IF;
END
$$;

ALTER TABLE obligation_disputes NO FORCE ROW LEVEL SECURITY;
ALTER TABLE obligation_disputes DISABLE TRIGGER trg_obligation_disputes_guard;

DROP TABLE IF EXISTS obligation_dispute_successors;
DROP FUNCTION IF EXISTS obligation_dispute_successors_guard();
DROP TABLE IF EXISTS obligation_dispute_quarantine;

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_decision_complete;
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_state_outcome;
ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_reconciliation;
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_reconciliation
    CHECK (reconciliation_status IN ('NONE','NEEDS_RECONCILIATION','RECONCILED'));

ALTER TABLE obligation_disputes DROP CONSTRAINT IF EXISTS ck_obl_dispute_status;
DROP INDEX IF EXISTS uq_obl_dispute_one_open;
UPDATE obligation_disputes SET status = 'RAISED'       WHERE status = 'OPEN';
UPDATE obligation_disputes SET status = 'UNDER_REVIEW' WHERE status = 'IN_REVIEW';
ALTER TABLE obligation_disputes ALTER COLUMN status SET DEFAULT 'RAISED';
ALTER TABLE obligation_disputes ADD CONSTRAINT ck_obl_dispute_status
    CHECK (status IN ('RAISED','UNDER_REVIEW','ESCALATED','RESOLVED','WITHDRAWN'));
CREATE UNIQUE INDEX uq_obl_dispute_one_open ON obligation_disputes (tenant_id, obligation_id)
    WHERE status IN ('RAISED','UNDER_REVIEW','ESCALATED');

ALTER TABLE obligation_disputes
    DROP COLUMN IF EXISTS scope_items,
    DROP COLUMN IF EXISTS resolution_evidence_refs,
    DROP COLUMN IF EXISTS decision_date,
    DROP COLUMN IF EXISTS effective_date,
    DROP COLUMN IF EXISTS decision_model;

CREATE OR REPLACE FUNCTION obligation_disputes_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'obligation_disputes rows are never deleted';
    END IF;
    IF OLD.status IN ('RESOLVED','WITHDRAWN') THEN
        RAISE EXCEPTION 'a closed obligation dispute cannot change';
    END IF;
    IF NEW.dispute_id <> OLD.dispute_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.obligation_id <> OLD.obligation_id
       OR NEW.raised_by <> OLD.raised_by OR NEW.reason <> OLD.reason OR NEW.raised_at <> OLD.raised_at
       OR NEW.disputed_scope <> OLD.disputed_scope OR NEW.legacy_origin <> OLD.legacy_origin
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

ALTER TABLE obligation_disputes ENABLE TRIGGER trg_obligation_disputes_guard;
ALTER TABLE obligation_disputes FORCE ROW LEVEL SECURITY;

COMMIT;
