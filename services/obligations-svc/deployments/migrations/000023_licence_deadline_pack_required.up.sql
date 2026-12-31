-- 000023: a CERTIFIED licence deadline always carries the released rule pack and its version (CTO round 2, Q2).
--
-- 000021 already requires pack_ref and pack_version on every CERTIFIED row. A database that applied the withdrawn 000022
-- text has had that requirement relaxed; this migration restores it, and does nothing to a database that never had it relaxed.
--
-- It does not weaken or rewrite anything. If a CERTIFIED row without a pack already exists, it stops and says so: such a row
-- is a certification that was never backed by a pack, the table is append-only, and what to do with it is a decision for
-- Legal and the rules owner (it must be quarantined by a reviewed procedure), not for a migration to make silently.
-- No pack identifier is ever invented to make a row fit.
BEGIN;

DO $$
DECLARE
    strict_present BOOLEAN;
    offending      BIGINT;
BEGIN
    ALTER TABLE licence_deadline_evaluations DROP CONSTRAINT IF EXISTS ck_licence_deadline_certified_complete;

    SELECT EXISTS (SELECT 1 FROM pg_constraint
                   WHERE conrelid = 'licence_deadline_evaluations'::regclass AND contype = 'c'
                     AND pg_get_constraintdef(oid) LIKE '%pack_ref IS NOT NULL%') INTO strict_present;
    IF strict_present THEN
        RETURN;  -- 000021's own constraint is still in force: nothing was relaxed.
    END IF;

    SELECT count(*) INTO offending FROM licence_deadline_evaluations
     WHERE result = 'CERTIFIED' AND (pack_ref IS NULL OR btrim(pack_ref) = '' OR pack_version IS NULL OR btrim(pack_version) = '');
    IF offending > 0 THEN
        RAISE EXCEPTION '000023 refused: % certified licence deadline evaluation(s) have no released rule pack. They must be quarantined by a reviewed procedure before the constraint can be restored.', offending;
    END IF;

    ALTER TABLE licence_deadline_evaluations
        ADD CONSTRAINT ck_licence_deadline_certified_complete CHECK (result <> 'CERTIFIED' OR (
            permit_version IS NOT NULL AND permit_expiry_date IS NOT NULL AND jurisdiction_code IS NOT NULL AND applicability_decision_id IS NOT NULL
            AND rule_id IS NOT NULL AND rule_version IS NOT NULL AND rule_hash IS NOT NULL
            AND pack_ref IS NOT NULL AND btrim(pack_ref) <> '' AND pack_version IS NOT NULL AND btrim(pack_version) <> ''
            AND regime IS NOT NULL AND anchor_date IS NOT NULL AND anchor_source IS NOT NULL AND anchor_precision IS NOT NULL
            AND direction IS NOT NULL AND magnitude IS NOT NULL AND unit IS NOT NULL AND calendar_code IS NOT NULL AND calendar_version IS NOT NULL
            AND timezone IS NOT NULL AND cutoff_time IS NOT NULL AND effective_date IS NOT NULL AND source_citation IS NOT NULL AND approver IS NOT NULL
            AND base_date IS NOT NULL AND calculation_receipt IS NOT NULL AND receipt_hash IS NOT NULL AND resolution_hash IS NOT NULL));
END $$;

COMMIT;
