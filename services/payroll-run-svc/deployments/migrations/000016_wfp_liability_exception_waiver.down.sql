-- A waiver is evidence. Rolling back would drop it (and leave rows the old CHECK refuses),
-- so the rollback refuses while any waived liability exception exists.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM wfp_liability_exceptions WHERE state = 'WAIVED') THEN
        RAISE EXCEPTION 'cannot roll back 000016: waived liability exceptions exist and their waiver evidence would be lost';
    END IF;
END;
$$;

DROP INDEX IF EXISTS idx_wfp_exc_waived;

-- Restore the 000010 guard.
CREATE OR REPLACE FUNCTION wfp_exc_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'liability exceptions are never deleted' USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id OR NEW.result_id IS DISTINCT FROM OLD.result_id OR NEW.code IS DISTINCT FROM OLD.code
       OR NEW.subject_key IS DISTINCT FROM OLD.subject_key OR NEW.detail IS DISTINCT FROM OLD.detail THEN
        RAISE EXCEPTION 'an exception''s identity is immutable' USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS wfp_exc_guard_trg ON wfp_liability_exceptions;
CREATE TRIGGER wfp_exc_guard_trg BEFORE UPDATE OR DELETE ON wfp_liability_exceptions FOR EACH ROW EXECUTE FUNCTION wfp_exc_guard();

ALTER TABLE wfp_liability_exceptions DROP CONSTRAINT IF EXISTS wfp_exc_waivable;
ALTER TABLE wfp_liability_exceptions DROP CONSTRAINT IF EXISTS wfp_exc_waiver_fields;
ALTER TABLE wfp_liability_exceptions DROP CONSTRAINT IF EXISTS wfp_exc_waiver;

ALTER TABLE wfp_liability_exceptions DROP CONSTRAINT IF EXISTS wfp_exc_resolved;
ALTER TABLE wfp_liability_exceptions ADD CONSTRAINT wfp_exc_resolved CHECK ((state = 'RESOLVED') = (resolved_at IS NOT NULL));
ALTER TABLE wfp_liability_exceptions DROP CONSTRAINT IF EXISTS wfp_exc_state;
ALTER TABLE wfp_liability_exceptions ADD CONSTRAINT wfp_exc_state CHECK (state IN ('OPEN', 'RESOLVED'));

ALTER TABLE wfp_liability_exceptions
    DROP COLUMN IF EXISTS waiver_evidence_ref,
    DROP COLUMN IF EXISTS waiver_reason,
    DROP COLUMN IF EXISTS waived_at,
    DROP COLUMN IF EXISTS waived_by,
    DROP COLUMN IF EXISTS raised_by;
