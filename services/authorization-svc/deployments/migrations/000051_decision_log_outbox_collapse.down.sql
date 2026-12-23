-- Reverses 000051. Rows already merged stay merged (their record carries the
-- attempt count); new refusals are queued one per decision again.
DROP INDEX IF EXISTS uq_decision_log_outbox_collapse_key;
ALTER TABLE decision_log_outbox DROP COLUMN IF EXISTS collapse_key;
