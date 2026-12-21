-- These tables are new in 000030: dropping them loses only Q15 review-cadence data.
BEGIN;
DROP TABLE IF EXISTS ip_review_schedule_changes;
DROP TABLE IF EXISTS ip_review_schedules;
DROP TABLE IF EXISTS ip_review_risk_tiers;
DROP TABLE IF EXISTS ip_review_policy_history;
DROP TABLE IF EXISTS ip_review_policies;
DROP FUNCTION IF EXISTS ip_review_append_only();
DROP FUNCTION IF EXISTS ip_review_schedule_bump();
DROP FUNCTION IF EXISTS ip_review_policy_guard();
COMMIT;
