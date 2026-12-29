-- Migration: 000038_ledger_journal_balance.up.sql
--
-- ZS-DATA-001 §11 "Ledger integrity constraint": "A posted journal entry must have at least two non-zero lines and
-- must balance according to the configured book/ledger currency basis. The database may enforce local structural
-- constraints, while the posting engine enforces accounting policy, period, currency, control-account and dimension
-- rules." (AK-INV: debits equal credits.)
--
-- Until now only application code held this: the journal API's balance check and the kernel's checkBalanced. Both
-- posting paths end in ledger_entries (appendLedgerEntries, inside the posting transaction), so the ledger is where
-- the database can hold it for every writer, present and future, including a direct SQL feed.
--
--   * Row shape (CHECK, immediate): amounts are non-negative and a line carries at most one side.
--   * Journal shape (constraint trigger, DEFERRABLE INITIALLY DEFERRED): when the transaction commits, every journal
--     it wrote to has at least two lines with an amount, and for each currency its debits equal its credits exactly.
--     Deferred because a journal's lines are inserted one statement at a time; the check runs once they all exist.
--   * Cost: a row trigger fires per inserted line, so each check records (transaction-local) the highest entry_seq it
--     covered; a later line of the same journal with a lower or equal entry_seq is already covered and is skipped. A
--     line written after the check (e.g. after SET CONSTRAINTS ... IMMEDIATE) has a higher entry_seq and re-checks.
--     So an n-line journal is checked once, over an index range (idx_ledger_entries_journal), not n times.
--
-- Existing rows: the CHECK is added NOT VALID (enforced for every new or updated row; existing rows are not
-- rescanned under a lock), and the journal check fires only on writes. Rows written before this migration are
-- counted and reported (WARNING) rather than failing the deploy; the runbook query is in SPEC_DEVIATIONS A17.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE ledger_entries
    ADD CONSTRAINT ledger_entries_line_shape
    CHECK (debit_amount >= 0 AND credit_amount >= 0 AND NOT (debit_amount > 0 AND credit_amount > 0)) NOT VALID;

CREATE OR REPLACE FUNCTION gl_ledger_journal_balanced() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    marker   TEXT := 'gl_ledger_bal.j' || replace(NEW.journal_id::text, '-', '');
    covered  BIGINT := COALESCE(NULLIF(current_setting(marker, true), ''), '0')::BIGINT;
    lines    INTEGER;
    max_seq  BIGINT;
    bad_ccy  TEXT;
    bad_dr   NUMERIC;
    bad_cr   NUMERIC;
BEGIN
    IF NEW.entry_seq <= covered THEN
        RETURN NULL; -- an earlier check of this journal, in this transaction, already covered this line
    END IF;

    SELECT count(*) FILTER (WHERE debit_amount <> 0 OR credit_amount <> 0), max(entry_seq)
      INTO lines, max_seq
      FROM ledger_entries
     WHERE tenant_id = NEW.tenant_id AND journal_id = NEW.journal_id;

    IF lines < 2 THEN
        RAISE EXCEPTION 'ledger journal % has % line(s) with an amount; a posted journal has at least two', NEW.journal_id, lines
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_journal_balanced';
    END IF;

    SELECT currency_code, sum(debit_amount), sum(credit_amount)
      INTO bad_ccy, bad_dr, bad_cr
      FROM ledger_entries
     WHERE tenant_id = NEW.tenant_id AND journal_id = NEW.journal_id
     GROUP BY currency_code
    HAVING sum(debit_amount) <> sum(credit_amount)
     LIMIT 1;

    IF FOUND THEN
        RAISE EXCEPTION 'ledger journal % does not balance in %: debits %, credits %', NEW.journal_id, bad_ccy, bad_dr, bad_cr
            USING ERRCODE = 'check_violation', CONSTRAINT = 'ledger_journal_balanced';
    END IF;

    PERFORM set_config(marker, max_seq::text, true);
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER ledger_journal_balanced
    AFTER INSERT ON ledger_entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION gl_ledger_journal_balanced();

-- Report what was already there. Runs as the migrating superuser, so row-level security does not hide any tenant.
DO $$
DECLARE
    shape_rows INTEGER;
    journals   INTEGER;
BEGIN
    SELECT count(*) INTO shape_rows FROM ledger_entries
     WHERE NOT (debit_amount >= 0 AND credit_amount >= 0 AND NOT (debit_amount > 0 AND credit_amount > 0));
    SELECT count(*) INTO journals FROM (
        SELECT tenant_id, journal_id FROM ledger_entries
         GROUP BY tenant_id, journal_id
        HAVING count(*) FILTER (WHERE debit_amount <> 0 OR credit_amount <> 0) < 2
        UNION
        SELECT tenant_id, journal_id FROM ledger_entries
         GROUP BY tenant_id, journal_id, currency_code
        HAVING sum(debit_amount) <> sum(credit_amount)
    ) j;
    IF shape_rows > 0 OR journals > 0 THEN
        RAISE WARNING 'ledger_entries holds % malformed line(s) and % unbalanced or one-line journal(s) written before 000038; they are not changed. See SPEC_DEVIATIONS A17.', shape_rows, journals;
    END IF;
END;
$$;

COMMIT;
