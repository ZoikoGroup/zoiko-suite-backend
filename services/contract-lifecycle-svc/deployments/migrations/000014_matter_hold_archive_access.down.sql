-- Refused while a matter is ON_HOLD or ARCHIVED: the earlier constraints do not allow those statuses.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM legal_matters WHERE status IN ('ON_HOLD','ARCHIVED')) THEN
        RAISE EXCEPTION '000014 down refused: paused or archived matters exist';
    END IF;
END $$;
DROP TABLE IF EXISTS legal_matter_access;
DROP FUNCTION IF EXISTS legal_matter_access_guard();
DROP TRIGGER IF EXISTS trg_legal_matters_status_guard ON legal_matters;
DROP FUNCTION IF EXISTS legal_matter_status_guard();
ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_paused;
ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_archived;
ALTER TABLE legal_matters DROP COLUMN IF EXISTS hold_reason, DROP COLUMN IF EXISTS held_by, DROP COLUMN IF EXISTS held_at,
    DROP COLUMN IF EXISTS resume_status, DROP COLUMN IF EXISTS archived_by, DROP COLUMN IF EXISTS archived_at, DROP COLUMN IF EXISTS archive_reason;
ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_status;
ALTER TABLE legal_matters ADD CONSTRAINT ck_matter_status CHECK (status IN ('OPEN','ACTIVE','SETTLING','CLOSED'));
ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_closed;
ALTER TABLE legal_matters ADD CONSTRAINT ck_matter_closed CHECK ((status = 'CLOSED') = (closed_at IS NOT NULL AND COALESCE(close_basis,'') <> ''));
