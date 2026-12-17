-- Optional optimistic concurrency for the two aggregates with state transitions: permits and filing_requirements.
-- row_version starts at 1 and is raised by one on every UPDATE by a BEFORE UPDATE trigger, so a caller can
-- send the row_version it read as expected_version and be refused (409 version_conflict) if the row moved.
-- The permit guard trigger (immutability of entity/type/authority, final statuses) is untouched. Child tables,
-- history (permit_events) and the outbox are not versioned.
BEGIN;

CREATE OR REPLACE FUNCTION bump_row_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE permits ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE permits ADD CONSTRAINT ck_permit_row_version CHECK (row_version >= 1);
DROP TRIGGER IF EXISTS trg_permits_row_version ON permits;
CREATE TRIGGER trg_permits_row_version BEFORE UPDATE ON permits FOR EACH ROW EXECUTE FUNCTION bump_row_version();

ALTER TABLE filing_requirements ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE filing_requirements ADD CONSTRAINT ck_filing_req_row_version CHECK (row_version >= 1);
DROP TRIGGER IF EXISTS trg_filing_requirements_row_version ON filing_requirements;
CREATE TRIGGER trg_filing_requirements_row_version BEFORE UPDATE ON filing_requirements FOR EACH ROW EXECUTE FUNCTION bump_row_version();

COMMIT;
