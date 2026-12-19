-- Restores the 000007 guard. Columns added by the up migration are dropped; rows inserted for legacy DISPUTED
-- obligations stay (history is never deleted) but lose their new-column data.
BEGIN;
CREATE OR REPLACE FUNCTION obligation_disputes_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'obligation_disputes rows are never deleted';
    END IF;
    IF OLD.status IN ('RESOLVED','WITHDRAWN') THEN
        RAISE EXCEPTION 'a closed obligation dispute cannot change';
    END IF;
    IF NEW.dispute_id <> OLD.dispute_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.obligation_id <> OLD.obligation_id
       OR NEW.raised_by <> OLD.raised_by OR NEW.reason <> OLD.reason OR NEW.raised_at <> OLD.raised_at THEN
        RAISE EXCEPTION 'the facts of a raised obligation dispute cannot change';
    END IF;
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
ALTER TABLE obligation_disputes
    DROP CONSTRAINT IF EXISTS ck_obl_dispute_scope, DROP CONSTRAINT IF EXISTS ck_obl_dispute_outcome,
    DROP CONSTRAINT IF EXISTS ck_obl_dispute_decision, DROP CONSTRAINT IF EXISTS ck_obl_dispute_subject_checker,
    DROP CONSTRAINT IF EXISTS ck_obl_dispute_override, DROP CONSTRAINT IF EXISTS ck_obl_dispute_reconciliation,
    DROP COLUMN IF EXISTS obligation_revision, DROP COLUMN IF EXISTS obligation_status_at_raise, DROP COLUMN IF EXISTS breach_snapshot,
    DROP COLUMN IF EXISTS disputed_scope, DROP COLUMN IF EXISTS originator_subject, DROP COLUMN IF EXISTS reviewer_id,
    DROP COLUMN IF EXISTS reviewer_subject, DROP COLUMN IF EXISTS resolved_subject, DROP COLUMN IF EXISTS outcome_code,
    DROP COLUMN IF EXISTS resolution_scope, DROP COLUMN IF EXISTS policy_version, DROP COLUMN IF EXISTS remedy_command_refs,
    DROP COLUMN IF EXISTS override_original_due_date, DROP COLUMN IF EXISTS override_revised_due_date,
    DROP COLUMN IF EXISTS override_authority, DROP COLUMN IF EXISTS override_evidence_refs, DROP COLUMN IF EXISTS override_by,
    DROP COLUMN IF EXISTS override_at, DROP COLUMN IF EXISTS reconciliation_status, DROP COLUMN IF EXISTS reconciliation_note,
    DROP COLUMN IF EXISTS reconciled_by, DROP COLUMN IF EXISTS reconciled_at, DROP COLUMN IF EXISTS legacy_origin;
COMMIT;
