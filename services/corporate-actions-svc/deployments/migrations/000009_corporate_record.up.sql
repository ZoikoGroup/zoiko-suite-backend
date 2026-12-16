-- LEG-01 Corporate Record (ZoikoSuite Legal, Corporate Governance & Contract Lifecycle spec, s3).
--
-- The corporate record book: constitutional documents, registry particulars, certificates, filing artifacts and
-- record-book entries for a legal entity. It does NOT own the legal entity's identity: that is ORG-03's, and the
-- particulars held here are the entity's recorded corporate facts, never a write-back into ORG-03.
--
-- The stored status is the step reached. A registry's acceptance or rejection is its own fact (corporate_record_filings)
-- and is separate from the record's legal effective date, which is supplied, never inferred from a filing date. Every
-- transition is written to an append-only event history; a superseded record is kept with the date range it was in
-- force, so the record book can be reconstructed as of any effective date or any recording date.

CREATE TABLE IF NOT EXISTS corporate_records (
    record_id        TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    legal_entity_id  TEXT        NOT NULL,
    record_type      TEXT        NOT NULL,
    -- A series groups the versions of one thing (the articles of association, the registry particulars).
    series_key       TEXT        NOT NULL,
    title            TEXT        NOT NULL,
    -- Registry particulars only: registered_name, registration_number, incorporation_date, registered_address,
    -- fiscal_year_end, share_capital_ref. Carried as given and not checked against ORG-03.
    particulars      JSONB       NOT NULL DEFAULT '{}'::jsonb,
    -- The evidence: a reference to the stored document and the digest the caller supplied for it. No vault link is
    -- verified, so the digest is whatever was supplied.
    document_ref     TEXT,
    digest_sha256    TEXT,
    parent_record_id TEXT,
    resolution_id    TEXT,
    filing_required  BOOLEAN     NOT NULL DEFAULT false,
    status           TEXT        NOT NULL DEFAULT 'DRAFT',
    effective_from   DATE,
    effective_to     DATE,
    effective_recorded_at  TIMESTAMPTZ,
    superseded_recorded_at TIMESTAMPTZ,
    supersedes_record_id   TEXT,
    superseded_by_record_id TEXT,
    withdrawn_reason TEXT,
    created_by       TEXT        NOT NULL,
    approved_by      TEXT,
    approved_at      TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (record_id, tenant_id),
    CONSTRAINT ck_corp_record_type CHECK (record_type IN
        ('REGISTRY_PARTICULARS', 'CONSTITUTIONAL_DOCUMENT', 'CERTIFICATE', 'FILING_ARTIFACT', 'RECORD_BOOK_ENTRY')),
    CONSTRAINT ck_corp_record_status CHECK (status IN
        ('DRAFT', 'APPROVED', 'FILED', 'ACCEPTED', 'REJECTED', 'EFFECTIVE', 'SUPERSEDED', 'WITHDRAWN', 'ARCHIVED')),
    CONSTRAINT ck_corp_record_digest CHECK (digest_sha256 IS NULL OR digest_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_corp_record_range CHECK (effective_to IS NULL OR effective_from IS NULL OR effective_to >= effective_from),
    CONSTRAINT ck_corp_record_effective_dated CHECK (status NOT IN ('EFFECTIVE', 'SUPERSEDED') OR effective_from IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS idx_corp_record_entity ON corporate_records (tenant_id, legal_entity_id, record_type, status);
CREATE INDEX IF NOT EXISTS idx_corp_record_series ON corporate_records (tenant_id, legal_entity_id, series_key, effective_from);

CREATE TABLE IF NOT EXISTS corporate_record_events (
    event_id    TEXT        NOT NULL,
    tenant_id   TEXT        NOT NULL,
    record_id   TEXT        NOT NULL,
    event_type  TEXT        NOT NULL,
    actor_id    TEXT        NOT NULL,
    detail      JSONB       NOT NULL DEFAULT '{}'::jsonb,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, tenant_id),
    CONSTRAINT fk_corp_record_event FOREIGN KEY (record_id, tenant_id) REFERENCES corporate_records (record_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_corp_record_events ON corporate_record_events (tenant_id, record_id, occurred_at);

-- A filing attempt and the registry's answer to it. Each row is one fact and is never edited: a timeout is recorded as
-- PENDING (unknown), and a later acknowledgement is a new row that points at the attempt it answers.
CREATE TABLE IF NOT EXISTS corporate_record_filings (
    filing_id         TEXT        NOT NULL,
    tenant_id         TEXT        NOT NULL,
    record_id         TEXT        NOT NULL,
    kind              TEXT        NOT NULL,
    outcome           TEXT        NOT NULL,
    -- The registry's own reference, as supplied. No registry adapter is connected, so it is not verified.
    registry_ref      TEXT,
    occurred_on       DATE        NOT NULL,
    reason            TEXT,
    answers_filing_id TEXT,
    recorded_by       TEXT        NOT NULL,
    recorded_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (filing_id, tenant_id),
    CONSTRAINT fk_corp_record_filing FOREIGN KEY (record_id, tenant_id) REFERENCES corporate_records (record_id, tenant_id),
    CONSTRAINT ck_corp_filing_kind CHECK (kind IN ('SUBMISSION', 'ACKNOWLEDGEMENT')),
    CONSTRAINT ck_corp_filing_outcome CHECK (outcome IN ('SUBMITTED', 'PENDING', 'ACCEPTED', 'REJECTED')),
    CONSTRAINT ck_corp_filing_pair CHECK (
        (kind = 'SUBMISSION' AND outcome IN ('SUBMITTED', 'PENDING')) OR
        (kind = 'ACKNOWLEDGEMENT' AND outcome IN ('ACCEPTED', 'REJECTED'))
    )
);
CREATE INDEX IF NOT EXISTS idx_corp_record_filings ON corporate_record_filings (tenant_id, record_id, recorded_at);

CREATE OR REPLACE FUNCTION corporate_record_guard() RETURNS trigger AS $$
BEGIN
    IF TG_TABLE_NAME = 'corporate_records' THEN
        IF TG_OP = 'DELETE' THEN
            RAISE EXCEPTION 'corporate_records is append-only: the record book is never deleted from';
        END IF;
        IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
           OR NEW.record_type IS DISTINCT FROM OLD.record_type
           OR NEW.series_key IS DISTINCT FROM OLD.series_key
           OR NEW.title IS DISTINCT FROM OLD.title
           OR NEW.particulars IS DISTINCT FROM OLD.particulars
           OR NEW.document_ref IS DISTINCT FROM OLD.document_ref
           OR NEW.digest_sha256 IS DISTINCT FROM OLD.digest_sha256
           OR NEW.parent_record_id IS DISTINCT FROM OLD.parent_record_id
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'corporate_records: the content of a record cannot be edited; supersede it with a new record';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_corporate_records_guard ON corporate_records;
CREATE TRIGGER trg_corporate_records_guard BEFORE UPDATE OR DELETE ON corporate_records
    FOR EACH ROW EXECUTE FUNCTION corporate_record_guard();
DROP TRIGGER IF EXISTS trg_corporate_record_events_guard ON corporate_record_events;
CREATE TRIGGER trg_corporate_record_events_guard BEFORE UPDATE OR DELETE ON corporate_record_events
    FOR EACH ROW EXECUTE FUNCTION corporate_record_guard();
DROP TRIGGER IF EXISTS trg_corporate_record_filings_guard ON corporate_record_filings;
CREATE TRIGGER trg_corporate_record_filings_guard BEFORE UPDATE OR DELETE ON corporate_record_filings
    FOR EACH ROW EXECUTE FUNCTION corporate_record_guard();

ALTER TABLE corporate_records ENABLE ROW LEVEL SECURITY;
ALTER TABLE corporate_records FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS corporate_records_tenant_isolation ON corporate_records;
CREATE POLICY corporate_records_tenant_isolation ON corporate_records FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE corporate_record_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE corporate_record_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS corporate_record_events_tenant_isolation ON corporate_record_events;
CREATE POLICY corporate_record_events_tenant_isolation ON corporate_record_events FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE corporate_record_filings ENABLE ROW LEVEL SECURITY;
ALTER TABLE corporate_record_filings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS corporate_record_filings_tenant_isolation ON corporate_record_filings;
CREATE POLICY corporate_record_filings_tenant_isolation ON corporate_record_filings FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- One version of the registry particulars, and of each constitutional document series, is in force at a time.
CREATE UNIQUE INDEX IF NOT EXISTS uq_corp_record_one_effective ON corporate_records (tenant_id, legal_entity_id, series_key)
    WHERE status = 'EFFECTIVE' AND record_type IN ('REGISTRY_PARTICULARS', 'CONSTITUTIONAL_DOCUMENT');
