-- Migration: 000030_insert_path_guards.down.sql
-- Rolls back BR-17d. The up migration rewrote no data; dropping the triggers and functions restores the previous
-- behaviour exactly (INSERTs are accepted from any path again).

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_guard_certificate_insert ON reconciliation_certificates;
DROP TRIGGER IF EXISTS trg_guard_book_population_lines_insert ON reconciliation_book_population_lines;
DROP TRIGGER IF EXISTS trg_guard_population_lines_insert ON reconciliation_population_lines;
DROP TRIGGER IF EXISTS trg_guard_population_insert ON reconciliation_populations;
DROP FUNCTION IF EXISTS guard_certificate_insert();
DROP FUNCTION IF EXISTS guard_population_lines_insert();
DROP FUNCTION IF EXISTS guard_population_insert();
DROP FUNCTION IF EXISTS bankrec_holds_account_day_exclusive(uuid, uuid, date);
DROP FUNCTION IF EXISTS bankrec_insert_guard_failed(text, text);

COMMIT;
