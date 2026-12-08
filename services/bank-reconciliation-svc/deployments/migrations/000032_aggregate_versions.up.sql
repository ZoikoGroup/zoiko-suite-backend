-- Migration: 000032_aggregate_versions.up.sql
-- BR-13 (part): expected-version concurrency for the aggregates a certification depends on.
--
-- The requirement (original specifications, not an engineering choice): ZS-API-001 A-08 "Mutation of existing
-- aggregates requires an expected version / conditional request unless explicitly append-only"; §10 "ETag/If-Match
-- is the normative wire representation of the aggregate version"; ZS-SVC-E-001 §4 "Approval/finality/certification
-- commands bind a protected-field fingerprint" and "Mutable aggregates use expected-version/ETag semantics";
-- ZS-CONTROL-001 §25 "Use expected_version / ETag semantics for exceptions, remediation and certification."
-- Without it a reviewer can approve, or a certifier can certify, a state that changed after they looked at it.
--
-- reconciliation_runs and bank_match_groups gain `version` (reconciling_items already has one). It is advanced by a
-- trigger, never by the caller: any UPDATE that changes a column other than `version` and `updated_at` adds one, so
-- every writer, including raw SQL, moves it, and a caller cannot set it. The service compares it with the caller's
-- If-Match value under the row lock and answers 412 on a mismatch.
--
-- Re-runnable. No existing row is rewritten beyond the column default (1).

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE reconciliation_runs ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE bank_match_groups ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1;

CREATE OR REPLACE FUNCTION bankrec_advance_run_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (to_jsonb(NEW) - 'version' - 'updated_at') IS DISTINCT FROM (to_jsonb(OLD) - 'version' - 'updated_at') THEN
        NEW.version := OLD.version + 1;
    ELSE
        NEW.version := OLD.version;
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_advance_run_version ON reconciliation_runs;
CREATE TRIGGER trg_advance_run_version BEFORE UPDATE ON reconciliation_runs
    FOR EACH ROW EXECUTE FUNCTION bankrec_advance_run_version();

CREATE OR REPLACE FUNCTION bankrec_advance_group_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (to_jsonb(NEW) - 'version') IS DISTINCT FROM (to_jsonb(OLD) - 'version') THEN
        NEW.version := OLD.version + 1;
    ELSE
        NEW.version := OLD.version;
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_advance_group_version ON bank_match_groups;
CREATE TRIGGER trg_advance_group_version BEFORE UPDATE ON bank_match_groups
    FOR EACH ROW EXECUTE FUNCTION bankrec_advance_group_version();

COMMIT;
