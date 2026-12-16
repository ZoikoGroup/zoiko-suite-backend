-- Migration: 000043_shadow_legacy_lines.up.sql
--
-- Tracker SL-01. An Equivalence Report (000040) kept the comparison rows but not the legacy extract it compared: where
-- several legacy accounts map to one ZoikoSuite account only their sum was kept, and lines_hash could not be checked
-- against anything stored. ZS-SVC-Z-001 INV-25 / DQC-03: a reconciliation is reproducible from its exact populations.
-- This keeps the extract as compared, one row per legacy account, in the canonical form lines_hash is computed over
-- (identifiers trimmed, amount in its exact text). Append-only, like the report. A report made before this migration
-- has no rows here.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE shadow_equivalence_legacy_lines (
    report_id       UUID NOT NULL REFERENCES shadow_equivalence_reports (report_id),
    tenant_id       UUID NOT NULL,
    legacy_account  TEXT NOT NULL,
    account_code    VARCHAR(64) NOT NULL,
    net_balance     NUMERIC NOT NULL,
    PRIMARY KEY (report_id, legacy_account)
);

ALTER TABLE shadow_equivalence_legacy_lines ENABLE ROW LEVEL SECURITY;
ALTER TABLE shadow_equivalence_legacy_lines FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON shadow_equivalence_legacy_lines
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID);

CREATE TRIGGER trg_reject_shadow_legacy_line_update BEFORE UPDATE OR DELETE ON shadow_equivalence_legacy_lines
    FOR EACH ROW EXECUTE FUNCTION reject_trial_balance_mutation();

COMMIT;
