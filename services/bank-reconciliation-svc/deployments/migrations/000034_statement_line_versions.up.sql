-- Migration: 000034_statement_line_versions.up.sql
-- BR-13 (part): expected-version concurrency for the single-line commands (match, unmatch, exception, propose,
-- confirm, reject).
--
-- Same requirement as 000032 (ZS-API-001 A-08 / §10, ZS-SVC-E-001 §4, ZS-CONTROL-001 §25): a reviewer must not act
-- on a statement line that changed after they read it. statement_lines gains `version`, advanced by a trigger and
-- never by the caller. Unlike 000032 the comparison is a plain row comparison (NEW IS DISTINCT FROM OLD, with the
-- version carried over first), not a jsonb round trip: statement_lines is the high-volume table and a bulk UPDATE
-- touches thousands of rows.
--
-- Re-runnable. No existing row is rewritten beyond the column default (1).

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE statement_lines ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1;

CREATE OR REPLACE FUNCTION bankrec_advance_line_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.version := OLD.version;
    IF NEW IS DISTINCT FROM OLD THEN
        NEW.version := OLD.version + 1;
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_advance_line_version ON statement_lines;
CREATE TRIGGER trg_advance_line_version BEFORE UPDATE ON statement_lines
    FOR EACH ROW EXECUTE FUNCTION bankrec_advance_line_version();

COMMIT;
