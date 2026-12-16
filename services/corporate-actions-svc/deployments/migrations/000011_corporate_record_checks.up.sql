-- Results of the checks a corporate record can be put through against the services that own the answer, kept
-- append-only so every check that was run (and what it said) stays on the record.
--
--   DOCUMENT    document-vault-svc: the document_ref names a vault document version, and, when a digest was
--               supplied, it equals the content hash the vault stored at ingest.
--   LEGAL_HOLD  retention-registry-svc: no active legal hold covers corporate records of this legal entity.
--
-- A check that could not be made is recorded as NOT_CHECKED with the reason (NOT_CONFIGURED, UNAVAILABLE,
-- NOT_A_VAULT_REFERENCE, ...). It is never recorded as passed. A record with no row for a kind reads NOT_CHECKED.
CREATE TABLE IF NOT EXISTS corporate_record_checks (
    check_id       TEXT        NOT NULL,
    tenant_id      TEXT        NOT NULL,
    record_id      TEXT        NOT NULL,
    check_kind     TEXT        NOT NULL,
    result         TEXT        NOT NULL,
    reason         TEXT        NOT NULL DEFAULT '',
    detail         JSONB       NOT NULL DEFAULT '{}'::jsonb,
    trigger_action TEXT        NOT NULL,
    checked_by     TEXT        NOT NULL,
    -- clock_timestamp(): two checks in one transaction keep the order they ran in.
    checked_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (check_id, tenant_id),
    CONSTRAINT fk_corp_record_check FOREIGN KEY (record_id, tenant_id) REFERENCES corporate_records (record_id, tenant_id),
    CONSTRAINT ck_corp_check_kind_result CHECK (
        (check_kind = 'DOCUMENT' AND result IN ('VERIFIED', 'MISMATCH', 'NOT_FOUND', 'NOT_CHECKED')) OR
        (check_kind = 'LEGAL_HOLD' AND result IN ('CLEAR', 'BLOCKED', 'NOT_CHECKED'))
    ),
    CONSTRAINT ck_corp_check_trigger CHECK (trigger_action IN ('CREATE', 'WITHDRAW', 'ARCHIVE', 'SUPERSEDE')),
    -- Only NOT_CHECKED needs a reason, and it must have one.
    CONSTRAINT ck_corp_check_reason CHECK (result <> 'NOT_CHECKED' OR reason <> '')
);
CREATE INDEX IF NOT EXISTS idx_corp_record_checks ON corporate_record_checks (tenant_id, record_id, check_kind, checked_at);

DROP TRIGGER IF EXISTS trg_corporate_record_checks_guard ON corporate_record_checks;
CREATE TRIGGER trg_corporate_record_checks_guard BEFORE UPDATE OR DELETE ON corporate_record_checks
    FOR EACH ROW EXECUTE FUNCTION corporate_record_guard();

ALTER TABLE corporate_record_checks ENABLE ROW LEVEL SECURITY;
ALTER TABLE corporate_record_checks FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS corporate_record_checks_tenant_isolation ON corporate_record_checks;
CREATE POLICY corporate_record_checks_tenant_isolation ON corporate_record_checks FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
