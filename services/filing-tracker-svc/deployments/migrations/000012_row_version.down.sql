BEGIN;

DROP TRIGGER IF EXISTS trg_filing_requirements_row_version ON filing_requirements;
ALTER TABLE filing_requirements DROP CONSTRAINT IF EXISTS ck_filing_req_row_version;
ALTER TABLE filing_requirements DROP COLUMN IF EXISTS row_version;

DROP TRIGGER IF EXISTS trg_permits_row_version ON permits;
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_row_version;
ALTER TABLE permits DROP COLUMN IF EXISTS row_version;

DROP FUNCTION IF EXISTS bump_row_version();

COMMIT;
