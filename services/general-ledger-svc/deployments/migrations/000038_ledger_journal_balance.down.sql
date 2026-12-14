-- Migration: 000038_ledger_journal_balance.down.sql — removes the database's hold on journal balance; the
-- application checks (journal API, kernel checkBalanced) remain.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS ledger_journal_balanced ON ledger_entries;
DROP FUNCTION IF EXISTS gl_ledger_journal_balanced();
ALTER TABLE ledger_entries DROP CONSTRAINT IF EXISTS ledger_entries_line_shape;

COMMIT;
