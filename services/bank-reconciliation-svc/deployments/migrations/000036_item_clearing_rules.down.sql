-- Migration: 000036_item_clearing_rules.down.sql
-- Removes the D2 backstop triggers. No data is touched; the service-level rules remain in the code.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_guard_reconciling_item_no_double_count ON reconciling_items;
DROP TRIGGER IF EXISTS trg_guard_reconciling_item_rules ON reconciling_items;
DROP FUNCTION IF EXISTS guard_reconciling_item_no_double_count();
DROP FUNCTION IF EXISTS guard_reconciling_item_rules();

COMMIT;
