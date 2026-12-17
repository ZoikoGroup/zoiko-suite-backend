-- Reverts 007_row_version.up.sql.
BEGIN;
DROP TRIGGER IF EXISTS trg_participants_row_version ON participants;
DROP TRIGGER IF EXISTS trg_signature_envelopes_row_version ON signature_envelopes;
DROP FUNCTION IF EXISTS bump_row_version();
ALTER TABLE participants DROP COLUMN IF EXISTS row_version;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS row_version;
COMMIT;
