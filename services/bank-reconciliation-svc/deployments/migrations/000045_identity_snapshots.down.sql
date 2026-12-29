-- Rollback of 000045: drops the identity evidence. Safe only while the STABLE_IDENTITY pass is off: it refuses to run
-- while any match group carries the VERIFIED_IDENTITY class (that evidence must not be lost).
BEGIN;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM bank_match_groups WHERE confidence = 'VERIFIED_IDENTITY') THEN
        RAISE EXCEPTION 'cannot roll back 000045: match groups made by the STABLE_IDENTITY pass exist';
    END IF;
END $$;
ALTER TABLE bank_match_groups DROP CONSTRAINT IF EXISTS bank_match_groups_confidence;
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_confidence CHECK (
    confidence IS NULL OR confidence IN ('EXACT_KEY', 'EXACT_AMOUNT_DATE', 'WITHIN_TOLERANCE'));
DROP TABLE IF EXISTS bank_match_group_identity_links;
DROP TABLE IF EXISTS reconciliation_identity_aliases;
DROP TABLE IF EXISTS reconciliation_identity_origins;
DROP TABLE IF EXISTS reconciliation_identity_snapshots;
DROP FUNCTION IF EXISTS guard_identity_link_insert();
DROP FUNCTION IF EXISTS guard_identity_child_insert();
DROP FUNCTION IF EXISTS guard_identity_snapshot_insert();
DROP FUNCTION IF EXISTS reject_identity_mutation();
COMMIT;
