-- A filing requirement can name the business object it reports on (a payroll
-- run, for example) so that object's owner can read the filings that gate its
-- close. The authority's answer is recorded either way: a confirmation with who
-- recorded it, or a rejection with its reason. Each step can carry an evidence
-- reference (the receipt, acknowledgement or rejection notice), stored as given.
BEGIN;

ALTER TABLE filing_requirements
    ADD COLUMN IF NOT EXISTS source_type               TEXT,
    ADD COLUMN IF NOT EXISTS source_ref                TEXT,
    ADD COLUMN IF NOT EXISTS submission_evidence_ref   TEXT,
    ADD COLUMN IF NOT EXISTS confirmed_by              TEXT,
    ADD COLUMN IF NOT EXISTS confirmation_evidence_ref TEXT,
    ADD COLUMN IF NOT EXISTS rejected_at               TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS rejected_by               TEXT,
    ADD COLUMN IF NOT EXISTS rejection_evidence_ref    TEXT;

-- A source is named in full or not at all.
ALTER TABLE filing_requirements DROP CONSTRAINT IF EXISTS filing_requirements_source_pair;
ALTER TABLE filing_requirements ADD CONSTRAINT filing_requirements_source_pair
    CHECK ((source_type IS NULL) = (source_ref IS NULL));

ALTER TABLE filing_requirements DROP CONSTRAINT IF EXISTS filing_requirements_status_known;
ALTER TABLE filing_requirements ADD CONSTRAINT filing_requirements_status_known
    CHECK (status IN ('SCHEDULED', 'DRAFT_READY', 'SUBMITTED', 'CONFIRMED', 'OVERDUE', 'REJECTED'));

-- A confirmation and a rejection are recorded by someone other than the submitter.
ALTER TABLE filing_requirements DROP CONSTRAINT IF EXISTS filing_requirements_response_not_submitter;
ALTER TABLE filing_requirements ADD CONSTRAINT filing_requirements_response_not_submitter
    CHECK ((confirmed_by IS NULL OR confirmed_by IS DISTINCT FROM submitted_by)
       AND (rejected_by  IS NULL OR rejected_by  IS DISTINCT FROM submitted_by));

CREATE INDEX IF NOT EXISTS idx_filing_req_source ON filing_requirements (tenant_id, source_type, source_ref);

COMMIT;
