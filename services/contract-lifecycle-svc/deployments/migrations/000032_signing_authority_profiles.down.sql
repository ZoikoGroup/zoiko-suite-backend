-- Drops only Q7 data: the profiles and the two columns added to submissions.
BEGIN;
ALTER TABLE contract_execution_submissions DROP COLUMN IF EXISTS authority_evaluation;
ALTER TABLE contract_execution_submissions DROP COLUMN IF EXISTS board_resolution_ref;
DROP TABLE IF EXISTS signing_authority_profiles;
DROP FUNCTION IF EXISTS signing_authority_profile_guard();
DROP FUNCTION IF EXISTS signing_authority_profile_bump_version();
COMMIT;
