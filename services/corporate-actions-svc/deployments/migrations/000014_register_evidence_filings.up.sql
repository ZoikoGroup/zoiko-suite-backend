-- LEG-02 / LEG-03: evidence attached to register records, and registry filings linked to share register changes.
--
-- Both tables are append-only child rows. They never change the aggregate they point at: attaching evidence or
-- recording a filing does not move a share class, a share transaction, an appointment or a declaration through its
-- lifecycle, and a late or rejected filing never changes when a register change took effect. A mistaken row is
-- answered with a further row, never edited or deleted.
--
-- No registry adapter is connected. registry_ref is the reference the caller supplied; it is not verified, and
-- an ACCEPTED or REJECTED acknowledgement is the caller's record of what the registry said, not a registry fact.

CREATE TABLE IF NOT EXISTS register_evidence (
    evidence_id         TEXT        NOT NULL,
    tenant_id           TEXT        NOT NULL,
    legal_entity_id     TEXT        NOT NULL,
    -- The register record the evidence supports. Polymorphic, so it is checked by the store inside the transaction.
    subject_type        TEXT        NOT NULL,
    subject_id          TEXT        NOT NULL,
    evidence_type       TEXT        NOT NULL,
    description         TEXT,
    -- The evidence: a reference to the stored document and the SHA-256 the caller supplied for it.
    document_ref        TEXT        NOT NULL,
    digest_sha256       TEXT        NOT NULL,
    -- What document-vault-svc said about it when it was attached: VERIFIED, or NOT_CHECKED with the reason.
    -- A vault that contradicts the document is refused before a row exists, so MISMATCH / NOT_FOUND are never stored.
    document_check        TEXT      NOT NULL,
    document_check_reason TEXT,
    recorded_by         TEXT        NOT NULL,
    recorded_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (evidence_id, tenant_id),
    CONSTRAINT ck_register_evidence_subject CHECK (subject_type IN
        ('SHARE_CLASS', 'SHARE_TRANSACTION', 'OFFICER_APPOINTMENT', 'BENEFICIAL_OWNER')),
    CONSTRAINT ck_register_evidence_type CHECK (evidence_type IN
        ('CONSTITUTIONAL_AUTHORITY', 'RESOLUTION_EXTRACT', 'TRANSFER_INSTRUMENT', 'SHARE_CERTIFICATE', 'CONSIDERATION',
         'CONSENT', 'ELIGIBILITY', 'IDENTITY', 'REGISTRY_RECEIPT', 'OTHER')),
    CONSTRAINT ck_register_evidence_digest CHECK (digest_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_register_evidence_check CHECK (document_check IN ('VERIFIED', 'NOT_CHECKED'))
);
-- The same document is attached to a record once.
CREATE UNIQUE INDEX IF NOT EXISTS uq_register_evidence_document
    ON register_evidence (tenant_id, subject_type, subject_id, document_ref, digest_sha256);
CREATE INDEX IF NOT EXISTS idx_register_evidence_subject
    ON register_evidence (tenant_id, subject_type, subject_id, recorded_at);

-- A registry filing against a share register change. A submission is the attempt; an acknowledgement is the answer
-- and points at the submission it answers. A timeout is a PENDING submission (outcome unknown), and a later answer
-- is a new row.
CREATE TABLE IF NOT EXISTS share_register_filings (
    filing_id         TEXT        NOT NULL,
    tenant_id         TEXT        NOT NULL,
    legal_entity_id   TEXT        NOT NULL,
    subject_type      TEXT        NOT NULL,
    subject_id        TEXT        NOT NULL,
    filing_type       TEXT        NOT NULL,
    kind              TEXT        NOT NULL,
    outcome           TEXT        NOT NULL,
    registry_ref      TEXT,
    occurred_on       DATE        NOT NULL,
    reason            TEXT,
    answers_filing_id TEXT,
    recorded_by       TEXT        NOT NULL,
    recorded_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (filing_id, tenant_id),
    CONSTRAINT ck_share_filing_subject CHECK (subject_type IN ('SHARE_CLASS', 'SHARE_TRANSACTION')),
    CONSTRAINT ck_share_filing_type CHECK (filing_type IN
        ('SHARE_CLASS_CREATION', 'SHARE_ISSUE', 'SHARE_TRANSFER', 'SHARE_CANCELLATION')),
    CONSTRAINT ck_share_filing_kind CHECK (kind IN ('SUBMISSION', 'ACKNOWLEDGEMENT')),
    CONSTRAINT ck_share_filing_outcome CHECK (outcome IN ('SUBMITTED', 'PENDING', 'ACCEPTED', 'REJECTED')),
    CONSTRAINT ck_share_filing_pair CHECK (
        (kind = 'SUBMISSION' AND outcome IN ('SUBMITTED', 'PENDING') AND answers_filing_id IS NULL) OR
        (kind = 'ACKNOWLEDGEMENT' AND outcome IN ('ACCEPTED', 'REJECTED') AND answers_filing_id IS NOT NULL
            AND COALESCE(registry_ref, '') <> '')
    ),
    CONSTRAINT fk_share_filing_answers FOREIGN KEY (answers_filing_id, tenant_id)
        REFERENCES share_register_filings (filing_id, tenant_id)
);
-- A submission is answered once.
CREATE UNIQUE INDEX IF NOT EXISTS uq_share_filing_answer
    ON share_register_filings (tenant_id, answers_filing_id) WHERE answers_filing_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_share_filings_subject
    ON share_register_filings (tenant_id, subject_type, subject_id, recorded_at);
CREATE INDEX IF NOT EXISTS idx_share_filings_entity
    ON share_register_filings (tenant_id, legal_entity_id, recorded_at);

CREATE OR REPLACE FUNCTION register_evidence_filings_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only: a mistaken row is answered with a further row, never edited or deleted', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_register_evidence_guard ON register_evidence;
CREATE TRIGGER trg_register_evidence_guard BEFORE UPDATE OR DELETE ON register_evidence
    FOR EACH ROW EXECUTE FUNCTION register_evidence_filings_guard();
DROP TRIGGER IF EXISTS trg_share_register_filings_guard ON share_register_filings;
CREATE TRIGGER trg_share_register_filings_guard BEFORE UPDATE OR DELETE ON share_register_filings
    FOR EACH ROW EXECUTE FUNCTION register_evidence_filings_guard();

ALTER TABLE register_evidence ENABLE ROW LEVEL SECURITY;
ALTER TABLE register_evidence FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS register_evidence_tenant_isolation ON register_evidence;
CREATE POLICY register_evidence_tenant_isolation ON register_evidence FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE share_register_filings ENABLE ROW LEVEL SECURITY;
ALTER TABLE share_register_filings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS share_register_filings_tenant_isolation ON share_register_filings;
CREATE POLICY share_register_filings_tenant_isolation ON share_register_filings FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
