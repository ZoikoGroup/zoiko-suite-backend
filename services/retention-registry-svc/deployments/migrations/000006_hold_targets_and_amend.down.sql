BEGIN;
DROP TABLE IF EXISTS hold_targets;
ALTER TABLE legal_holds DROP COLUMN IF EXISTS scope_revision;
COMMIT;
