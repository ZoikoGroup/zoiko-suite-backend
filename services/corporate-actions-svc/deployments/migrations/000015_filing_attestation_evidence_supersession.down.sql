-- Reverses 000015. Acknowledgement and resolution rows recorded after it are removed first (the append-only guard
-- on share_register_filings is lifted for that statement only), because the older constraints do not allow them.
DROP VIEW IF EXISTS register_evidence_links;
DROP TRIGGER IF EXISTS trg_register_evidence_link_independence ON register_evidence_link_events;
DROP FUNCTION IF EXISTS register_evidence_link_independence_guard();
DROP TABLE IF EXISTS register_evidence_link_events;
DROP TABLE IF EXISTS share_filing_transport_events;
DROP TABLE IF EXISTS share_filing_reviews;
DROP TRIGGER IF EXISTS trg_share_filing_independence ON share_register_filings;
DROP FUNCTION IF EXISTS share_filing_independence_guard();
ALTER TABLE share_register_filings DISABLE TRIGGER trg_share_register_filings_guard;
DELETE FROM share_register_filings WHERE kind = 'RESOLUTION';
ALTER TABLE share_register_filings ENABLE TRIGGER trg_share_register_filings_guard;
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_ack_attested;
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_rule_source;
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_pair;
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_outcome;
ALTER TABLE share_register_filings DROP CONSTRAINT IF EXISTS ck_share_filing_kind;
ALTER TABLE share_register_filings ADD CONSTRAINT ck_share_filing_kind CHECK (kind IN ('SUBMISSION', 'ACKNOWLEDGEMENT'));
ALTER TABLE share_register_filings ADD CONSTRAINT ck_share_filing_outcome CHECK (outcome IN ('SUBMITTED', 'PENDING', 'ACCEPTED', 'REJECTED'));
ALTER TABLE share_register_filings ADD CONSTRAINT ck_share_filing_pair CHECK (
    (kind = 'SUBMISSION' AND outcome IN ('SUBMITTED', 'PENDING') AND answers_filing_id IS NULL) OR
    (kind = 'ACKNOWLEDGEMENT' AND outcome IN ('ACCEPTED', 'REJECTED') AND answers_filing_id IS NOT NULL
        AND COALESCE(registry_ref, '') <> '')
);
ALTER TABLE share_register_filings
    DROP COLUMN IF EXISTS on_behalf_of, DROP COLUMN IF EXISTS prepared_by, DROP COLUMN IF EXISTS form_code,
    DROP COLUMN IF EXISTS due_date, DROP COLUMN IF EXISTS rule_pack_ref, DROP COLUMN IF EXISTS review_id,
    DROP COLUMN IF EXISTS reviewed_by, DROP COLUMN IF EXISTS authority_reference, DROP COLUMN IF EXISTS received_at,
    DROP COLUMN IF EXISTS document_hash, DROP COLUMN IF EXISTS source_artifact_ref;
