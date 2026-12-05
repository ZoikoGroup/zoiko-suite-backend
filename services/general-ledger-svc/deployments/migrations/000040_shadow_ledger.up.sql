-- Migration: 000040_shadow_ledger.up.sql
--
-- Blueprint Phase 3 "Shadow Ledger": pilot customers run their existing finance system in parallel with ZoikoSuite,
-- compare outputs and get Equivalence Reports; exit criterion "shadow-mode finance equivalence reporting
-- operational", gate "Shadow Equivalence: parity against legacy-system outputs", metric "shadow-equivalence success
-- rate". ZS-SVC-V-001 PDC-I-23: shadow evaluation never mutates production data.
--
-- A report compares a legacy system's trial balance (a frozen extract: its hash, reference and lines, each legacy
-- account mapped to a ZoikoSuite account) with a VALIDATED trial balance dataset of the same entity, period and book
-- (ACC-15, migration 000039), account by account. Both tables are append-only: a report is evidence, and a later
-- comparison is a new report. Nothing here writes to the ledger.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE shadow_equivalence_reports (
    report_id                  UUID PRIMARY KEY,
    tenant_id                  UUID NOT NULL,
    legal_entity_id            UUID NOT NULL,
    fiscal_period              VARCHAR(20) NOT NULL,
    book_id                    VARCHAR(255),
    trial_balance_snapshot_id  UUID NOT NULL REFERENCES trial_balance_snapshots (trial_balance_snapshot_id),
    source_system              TEXT NOT NULL,
    source_extract_ref         TEXT NOT NULL,
    source_extract_hash        CHAR(64) NOT NULL,
    lines_hash                 CHAR(64) NOT NULL,
    tolerance                  NUMERIC NOT NULL,
    verdict                    VARCHAR(20) NOT NULL,
    account_count              INTEGER NOT NULL,
    matched_count              INTEGER NOT NULL,
    different_count            INTEGER NOT NULL,
    only_legacy_count          INTEGER NOT NULL,
    only_zoiko_count           INTEGER NOT NULL,
    legacy_total_debit         NUMERIC NOT NULL,
    legacy_total_credit        NUMERIC NOT NULL,
    zoiko_total_debit          NUMERIC NOT NULL,
    zoiko_total_credit         NUMERIC NOT NULL,
    report_hash                CHAR(64) NOT NULL,
    created_by                 VARCHAR(255) NOT NULL,
    created_at                 TIMESTAMPTZ NOT NULL,
    CONSTRAINT shadow_reports_verdict CHECK (verdict IN ('EQUIVALENT', 'NOT_EQUIVALENT')),
    CONSTRAINT shadow_reports_tolerance CHECK (tolerance >= 0),
    CONSTRAINT shadow_reports_hashes CHECK (source_extract_hash ~ '^[0-9a-f]{64}$' AND lines_hash ~ '^[0-9a-f]{64}$' AND report_hash ~ '^[0-9a-f]{64}$')
);

-- One report per dataset, extract and tolerance: a retry returns the report already made.
CREATE UNIQUE INDEX uq_shadow_reports_input ON shadow_equivalence_reports
    (tenant_id, trial_balance_snapshot_id, source_extract_hash, lines_hash, tolerance);
CREATE INDEX idx_shadow_reports_scope ON shadow_equivalence_reports (tenant_id, legal_entity_id, fiscal_period, created_at);

CREATE TABLE shadow_equivalence_lines (
    report_id        UUID NOT NULL REFERENCES shadow_equivalence_reports (report_id),
    tenant_id        UUID NOT NULL,
    account_code     VARCHAR(64) NOT NULL,
    legacy_accounts  TEXT[] NOT NULL,
    legacy_net       NUMERIC NOT NULL,
    zoiko_net        NUMERIC NOT NULL,
    difference       NUMERIC NOT NULL,
    status           VARCHAR(20) NOT NULL,
    PRIMARY KEY (report_id, account_code),
    CONSTRAINT shadow_lines_status CHECK (status IN ('MATCHED', 'DIFFERENT', 'ONLY_LEGACY', 'ONLY_ZOIKO'))
);

ALTER TABLE shadow_equivalence_reports ENABLE ROW LEVEL SECURITY;
ALTER TABLE shadow_equivalence_reports FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON shadow_equivalence_reports
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID);
ALTER TABLE shadow_equivalence_lines ENABLE ROW LEVEL SECURITY;
ALTER TABLE shadow_equivalence_lines FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON shadow_equivalence_lines
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID);

-- Evidence is never edited: reuse the trial balance's append-only guard.
CREATE TRIGGER trg_reject_shadow_report_update BEFORE UPDATE OR DELETE ON shadow_equivalence_reports
    FOR EACH ROW EXECUTE FUNCTION reject_trial_balance_mutation();
CREATE TRIGGER trg_reject_shadow_line_update BEFORE UPDATE OR DELETE ON shadow_equivalence_lines
    FOR EACH ROW EXECUTE FUNCTION reject_trial_balance_mutation();

COMMIT;
