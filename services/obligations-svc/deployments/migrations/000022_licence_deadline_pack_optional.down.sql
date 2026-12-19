BEGIN;
-- 000022 down: require the pack again. Refused while a certified row without one exists (the table is append-only, so such
-- a row cannot be removed or amended to fit).
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM licence_deadline_evaluations WHERE result = 'CERTIFIED' AND (pack_ref IS NULL OR pack_version IS NULL)) THEN
        RAISE EXCEPTION '000022 down refused: certified licence deadline evaluations without a pack exist';
    END IF;
END $$;
ALTER TABLE licence_deadline_evaluations DROP CONSTRAINT IF EXISTS ck_licence_deadline_certified_complete;
ALTER TABLE licence_deadline_evaluations
    ADD CONSTRAINT ck_licence_deadline_certified_complete CHECK (result <> 'CERTIFIED' OR (
        permit_version IS NOT NULL AND permit_expiry_date IS NOT NULL AND jurisdiction_code IS NOT NULL AND applicability_decision_id IS NOT NULL
        AND rule_id IS NOT NULL AND rule_version IS NOT NULL AND rule_hash IS NOT NULL AND pack_ref IS NOT NULL AND pack_version IS NOT NULL
        AND regime IS NOT NULL AND anchor_date IS NOT NULL AND anchor_source IS NOT NULL AND anchor_precision IS NOT NULL
        AND direction IS NOT NULL AND magnitude IS NOT NULL AND unit IS NOT NULL AND calendar_code IS NOT NULL AND calendar_version IS NOT NULL
        AND timezone IS NOT NULL AND cutoff_time IS NOT NULL AND effective_date IS NOT NULL AND source_citation IS NOT NULL AND approver IS NOT NULL
        AND base_date IS NOT NULL AND calculation_receipt IS NOT NULL AND receipt_hash IS NOT NULL AND resolution_hash IS NOT NULL));
COMMIT;
