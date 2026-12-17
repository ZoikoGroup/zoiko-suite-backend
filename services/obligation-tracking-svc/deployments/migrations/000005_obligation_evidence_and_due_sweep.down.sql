BEGIN;
DROP INDEX IF EXISTS idx_obligations_due_scan;
DROP POLICY IF EXISTS obligations_due_scan ON obligations;
DROP TABLE IF EXISTS obligation_evidence;
DROP FUNCTION IF EXISTS obligation_evidence_guard();
COMMIT;
