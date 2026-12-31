-- These tables are new in 000029: dropping them loses only Q11 data.
BEGIN;
DROP TABLE IF EXISTS contract_execution_records;
DROP TABLE IF EXISTS contract_execution_reviews;
DROP TABLE IF EXISTS contract_execution_submissions;
DROP TABLE IF EXISTS execution_policies;
DROP FUNCTION IF EXISTS contract_execution_record_guard();
DROP FUNCTION IF EXISTS contract_execution_review_guard();
DROP FUNCTION IF EXISTS contract_execution_submission_guard();
DROP FUNCTION IF EXISTS execution_policy_guard();
DROP FUNCTION IF EXISTS execution_policy_bump_version();
COMMIT;
