BEGIN;
DROP TRIGGER IF EXISTS trg_obligations_row_version ON obligations;
DROP FUNCTION IF EXISTS obligations_bump_row_version();
ALTER TABLE obligations DROP COLUMN IF EXISTS row_version;
COMMIT;
