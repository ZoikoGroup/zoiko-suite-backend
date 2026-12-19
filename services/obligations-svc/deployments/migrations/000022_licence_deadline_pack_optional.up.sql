BEGIN;
-- 000022: the released pack is optional provenance of a certified licence deadline (rule resolution contract, CTO directive Q8).
--
-- 000021 required pack_ref and pack_version on every CERTIFIED row. jurisdiction-rules-svc resolves the PUBLISHED schema-v2 rule
-- in force (POST /v1/obligation-rules:resolve) and cannot yet compile a v2 rule into a released pack, so no real rule can name
-- one. The pack stays recorded whenever the rule service states it (the columns and the resolution JSON are unchanged); it is just
-- no longer demanded. Everything else a certified row must hold is unchanged. This migration only relaxes that one requirement.
DO $$
DECLARE c TEXT;
BEGIN
    FOR c IN SELECT conname FROM pg_constraint
             WHERE conrelid = 'licence_deadline_evaluations'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%pack_ref IS NOT NULL%'
    LOOP
        EXECUTE format('ALTER TABLE licence_deadline_evaluations DROP CONSTRAINT %I', c);
    END LOOP;
END $$;

ALTER TABLE licence_deadline_evaluations
    ADD CONSTRAINT ck_licence_deadline_certified_complete CHECK (result <> 'CERTIFIED' OR (
        permit_version IS NOT NULL AND permit_expiry_date IS NOT NULL AND jurisdiction_code IS NOT NULL AND applicability_decision_id IS NOT NULL
        AND rule_id IS NOT NULL AND rule_version IS NOT NULL AND rule_hash IS NOT NULL
        AND regime IS NOT NULL AND anchor_date IS NOT NULL AND anchor_source IS NOT NULL AND anchor_precision IS NOT NULL
        AND direction IS NOT NULL AND magnitude IS NOT NULL AND unit IS NOT NULL AND calendar_code IS NOT NULL AND calendar_version IS NOT NULL
        AND timezone IS NOT NULL AND cutoff_time IS NOT NULL AND effective_date IS NOT NULL AND source_citation IS NOT NULL AND approver IS NOT NULL
        AND base_date IS NOT NULL AND calculation_receipt IS NOT NULL AND receipt_hash IS NOT NULL AND resolution_hash IS NOT NULL));
COMMIT;
