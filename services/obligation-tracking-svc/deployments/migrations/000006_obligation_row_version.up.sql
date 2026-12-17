-- Optional optimistic concurrency for the obligation aggregate. row_version starts at 1 and is bumped by a BEFORE
-- UPDATE trigger on every change, so a caller can pass expected_version (body) or X-Expected-Version (header) to a
-- state-changing command and be refused 409 version_conflict if the row moved. The check itself runs in the service,
-- inside the command's transaction, under the row lock. obligation_evidence (append-only) is not touched.
BEGIN;

ALTER TABLE obligations ADD COLUMN IF NOT EXISTS row_version bigint NOT NULL DEFAULT 1;

CREATE OR REPLACE FUNCTION obligations_bump_row_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_obligations_row_version ON obligations;
CREATE TRIGGER trg_obligations_row_version BEFORE UPDATE ON obligations
    FOR EACH ROW EXECUTE FUNCTION obligations_bump_row_version();

COMMIT;
