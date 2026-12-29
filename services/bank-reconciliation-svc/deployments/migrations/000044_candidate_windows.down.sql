-- Rollback of 000044: drops the candidate window evidence. Safe only while the tolerance pass is off (no run depends on a
-- window): match groups made by the tolerance pass keep their own record of the pass and confidence.
BEGIN;
DROP TABLE IF EXISTS reconciliation_candidate_window_lines;
DROP TABLE IF EXISTS reconciliation_candidate_windows;
DROP FUNCTION IF EXISTS guard_candidate_window_line_insert();
DROP FUNCTION IF EXISTS guard_candidate_window_insert();
DROP FUNCTION IF EXISTS reject_candidate_window_mutation();
COMMIT;
