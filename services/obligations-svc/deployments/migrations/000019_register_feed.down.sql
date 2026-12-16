BEGIN;
DROP TABLE IF EXISTS register_feed_attempts;
DROP TABLE IF EXISTS register_feed_intake;
DROP TABLE IF EXISTS register_feed_rules;
DROP FUNCTION IF EXISTS register_feed_intake_guard();
DROP FUNCTION IF EXISTS register_feed_rules_guard();
COMMIT;
