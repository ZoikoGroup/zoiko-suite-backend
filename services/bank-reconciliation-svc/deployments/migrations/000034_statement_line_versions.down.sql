-- Migration: 000034_statement_line_versions.down.sql
-- Rolls back BR-13 (part) for statement lines. The version counter is not evidence; no other data is touched.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_advance_line_version ON statement_lines;
DROP FUNCTION IF EXISTS bankrec_advance_line_version();
ALTER TABLE statement_lines DROP COLUMN IF EXISTS version;

COMMIT;
