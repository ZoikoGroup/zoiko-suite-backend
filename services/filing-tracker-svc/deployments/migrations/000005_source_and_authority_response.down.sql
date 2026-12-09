BEGIN;

DROP INDEX IF EXISTS idx_filing_req_source;
ALTER TABLE filing_requirements DROP CONSTRAINT IF EXISTS filing_requirements_response_not_submitter;
ALTER TABLE filing_requirements DROP CONSTRAINT IF EXISTS filing_requirements_status_known;
ALTER TABLE filing_requirements DROP CONSTRAINT IF EXISTS filing_requirements_source_pair;
ALTER TABLE filing_requirements
    DROP COLUMN IF EXISTS rejection_evidence_ref,
    DROP COLUMN IF EXISTS rejected_by,
    DROP COLUMN IF EXISTS rejected_at,
    DROP COLUMN IF EXISTS confirmation_evidence_ref,
    DROP COLUMN IF EXISTS confirmed_by,
    DROP COLUMN IF EXISTS submission_evidence_ref,
    DROP COLUMN IF EXISTS source_ref,
    DROP COLUMN IF EXISTS source_type;

COMMIT;
