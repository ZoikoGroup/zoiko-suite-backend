-- Migration: 000044_candidate_windows.up.sql
--
-- BR-04c, CTO directive ZS-BNK05-CTO-001 D4.4: the frozen candidate window. A population SEPARATE from the as-of book
-- population: the cash account's postings in the days up to the statement date, read once and COPIED here, so the
-- date-tolerance pass reads stored evidence and what a run saw can be shown later. It changes no existing table, no hash,
-- no balance proof and no certificate. Postings dated after the statement date are never in it (D4.4: future evidence
-- needs a later run or a governed supersession).
--
--   * reconciliation_candidate_windows: one row per run (UNIQUE run_id): bounds, the account, the pinned tolerance that
--     sized it (policy id, version, digest), count, exact total, content hash, the source's watermark and query.
--   * reconciliation_candidate_window_lines: every posting, with the journal's status, the journal it reverses (if any),
--     when it was posted, and whether it is also in the run's as-of book population (in_as_of).
--
-- Both append-only, tenant-isolated (FORCE RLS), and written only while the run is not CERTIFIED, SUPERSEDED, FAILED or
-- REPERFORMED. New tables only: nothing existing is rewritten. Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS reconciliation_candidate_windows (
    window_id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id                UUID NOT NULL,
    run_id                   UUID NOT NULL REFERENCES reconciliation_runs(run_id),
    population_id            UUID NOT NULL REFERENCES reconciliation_populations(population_id),
    cash_account_code        VARCHAR(64) NOT NULL,
    date_from                DATE NOT NULL,
    date_to                  DATE NOT NULL,
    tolerance_days           INTEGER NOT NULL,
    tolerance_policy_id      VARCHAR(255) NOT NULL,
    tolerance_policy_version INTEGER NOT NULL,
    tolerance_policy_digest  VARCHAR(128) NOT NULL,
    line_count               INTEGER NOT NULL,
    total_amount             NUMERIC NOT NULL,
    window_hash              VARCHAR(64) NOT NULL,
    source_watermark         TEXT NOT NULL,
    source                   TEXT NOT NULL,
    frozen_by                VARCHAR(255) NOT NULL,
    frozen_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT candidate_windows_one_per_run UNIQUE (run_id),
    CONSTRAINT candidate_windows_bounds CHECK (date_from <= date_to AND tolerance_days BETWEEN 1 AND 10
                                               AND date_to - date_from = tolerance_days),
    CONSTRAINT candidate_windows_counts CHECK (line_count >= 0),
    CONSTRAINT candidate_windows_total_precision CHECK (scale(total_amount) <= 12 AND abs(total_amount) < 1e26)
);

CREATE TABLE IF NOT EXISTS reconciliation_candidate_window_lines (
    id                BIGSERIAL PRIMARY KEY,
    window_id         UUID NOT NULL REFERENCES reconciliation_candidate_windows(window_id),
    tenant_id         UUID NOT NULL,
    record_id         VARCHAR(255) NOT NULL,   -- general-ledger-svc journal_line_id
    journal_id        VARCHAR(255) NOT NULL,
    reference         VARCHAR(255) NOT NULL,
    account_code      VARCHAR(64)  NOT NULL,
    amount            NUMERIC      NOT NULL,   -- signed: positive = money into the account
    currency          VARCHAR(16)  NOT NULL,
    transaction_date  DATE         NOT NULL,
    posted_at         TIMESTAMPTZ,
    journal_status    VARCHAR(32)  NOT NULL DEFAULT '',
    reversal_of       VARCHAR(255) NOT NULL DEFAULT '',
    in_as_of          BOOLEAN      NOT NULL,
    CONSTRAINT candidate_window_lines_unique_record UNIQUE (window_id, record_id),
    CONSTRAINT candidate_window_lines_money_precision CHECK (scale(amount) <= 12 AND abs(amount) < 1e26)
);

CREATE INDEX IF NOT EXISTS idx_candidate_window_lines_journal ON reconciliation_candidate_window_lines (window_id, journal_id);

ALTER TABLE reconciliation_candidate_windows ENABLE ROW LEVEL SECURITY;
ALTER TABLE reconciliation_candidate_windows FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON reconciliation_candidate_windows;
CREATE POLICY tenant_isolation_policy ON reconciliation_candidate_windows FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

ALTER TABLE reconciliation_candidate_window_lines ENABLE ROW LEVEL SECURITY;
ALTER TABLE reconciliation_candidate_window_lines FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON reconciliation_candidate_window_lines;
CREATE POLICY tenant_isolation_policy ON reconciliation_candidate_window_lines FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

CREATE OR REPLACE FUNCTION reject_candidate_window_mutation() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION '% rows are append-only evidence', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_reject_candidate_window_mutation ON reconciliation_candidate_windows;
CREATE TRIGGER trg_reject_candidate_window_mutation
    BEFORE UPDATE OR DELETE ON reconciliation_candidate_windows
    FOR EACH ROW EXECUTE FUNCTION reject_candidate_window_mutation();

DROP TRIGGER IF EXISTS trg_reject_candidate_window_line_mutation ON reconciliation_candidate_window_lines;
CREATE TRIGGER trg_reject_candidate_window_line_mutation
    BEFORE UPDATE OR DELETE ON reconciliation_candidate_window_lines
    FOR EACH ROW EXECUTE FUNCTION reject_candidate_window_mutation();

-- A window is written only for a run that is still open, beside that run's own population.
CREATE OR REPLACE FUNCTION guard_candidate_window_insert() RETURNS TRIGGER AS $$
DECLARE
    r_status text;
    p_run    uuid;
BEGIN
    SELECT status INTO r_status FROM reconciliation_runs WHERE run_id = NEW.run_id AND tenant_id = NEW.tenant_id;
    IF NOT FOUND THEN
        PERFORM bankrec_insert_guard_failed('a candidate window', 'must belong to an existing run');
    END IF;
    IF r_status IN ('CERTIFIED', 'SUPERSEDED', 'FAILED', 'REPERFORMED') THEN
        PERFORM bankrec_insert_guard_failed('a candidate window', format('cannot be frozen into a %s run', r_status));
    END IF;
    SELECT run_id INTO p_run FROM reconciliation_populations WHERE population_id = NEW.population_id AND tenant_id = NEW.tenant_id;
    IF p_run IS DISTINCT FROM NEW.run_id THEN
        PERFORM bankrec_insert_guard_failed('a candidate window', 'must sit beside its own run''s frozen population');
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guard_candidate_window_insert ON reconciliation_candidate_windows;
CREATE TRIGGER trg_guard_candidate_window_insert BEFORE INSERT ON reconciliation_candidate_windows
    FOR EACH ROW EXECUTE FUNCTION guard_candidate_window_insert();

CREATE OR REPLACE FUNCTION guard_candidate_window_line_insert() RETURNS TRIGGER AS $$
DECLARE
    w_run  uuid;
    r_status text;
BEGIN
    SELECT run_id INTO w_run FROM reconciliation_candidate_windows WHERE window_id = NEW.window_id AND tenant_id = NEW.tenant_id;
    IF NOT FOUND THEN
        PERFORM bankrec_insert_guard_failed('a candidate window line', 'must belong to an existing window of the same tenant');
    END IF;
    SELECT status INTO r_status FROM reconciliation_runs WHERE run_id = w_run;
    IF r_status IN ('CERTIFIED', 'SUPERSEDED', 'FAILED', 'REPERFORMED') THEN
        PERFORM bankrec_insert_guard_failed('a candidate window line', format('cannot be added to a %s run', r_status));
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guard_candidate_window_line_insert ON reconciliation_candidate_window_lines;
CREATE TRIGGER trg_guard_candidate_window_line_insert BEFORE INSERT ON reconciliation_candidate_window_lines
    FOR EACH ROW EXECUTE FUNCTION guard_candidate_window_line_insert();

COMMIT;
