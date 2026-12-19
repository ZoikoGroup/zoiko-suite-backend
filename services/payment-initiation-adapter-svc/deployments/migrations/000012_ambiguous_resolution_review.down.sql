-- Migration 000012 down. Refused once any resolution proposal exists: dropping them would erase who proposed,
-- confirmed or declined an outcome for money that may have moved, and would leave confirmed resolutions without
-- their second person.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ambiguous_resolution_proposals) THEN
        RAISE EXCEPTION '000012 down refused: ambiguous-attempt resolution proposals are recorded';
    END IF;
END $$;

ALTER TABLE payment_initiation_attempts DROP CONSTRAINT IF EXISTS payment_attempts_resolution_reviewed;
ALTER TABLE payment_initiation_attempts
    DROP COLUMN IF EXISTS resolution_confirmed_by_principal_id,
    DROP COLUMN IF EXISTS resolution_proposal_id;
DROP TABLE IF EXISTS ambiguous_resolution_proposals;
DROP FUNCTION IF EXISTS guard_resolution_proposal();
