-- Migration: 015_bank_value_dates.up.sql
--
-- TR-05c1 (CTO directive ZS-FIN-CTO-002 T8: "authenticate debit and credit settlement and value dates per leg";
-- ZS-FIN-CTO-003 Q18: "UTC BNK-07 status receipt date is not the accounting or bank value date ... do not fabricate
-- date"). BNK-04 lists "booking/value dates" on the raw and the canonical transaction; until now a line had one date,
-- posted_date (the booking date).
--
--   * bank_statement_lines.value_date:        the bank's value date as the statement gave it; NULL = the bank gave none.
--   * bank_transactions_canonical.value_date: copied from its line; an insert guard refuses any other value, and the
--                                             immutability trigger now covers it.
--   * bank_inbound_settlements.bank_value_date: the credit's value date, from its canonical transaction (same guard).
--                                             The existing value_date column is the booking date and stays as it is:
--                                             it is in the settlement key and in AR-08's receipt (banking B17).
--
-- Rows already stored keep NULL: their value date is unknown, and the booking date is never copied in. New nullable
-- columns with no default are catalog-only (no table rewrite). Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE bank_statement_lines        ADD COLUMN IF NOT EXISTS value_date      DATE NULL;
ALTER TABLE bank_transactions_canonical ADD COLUMN IF NOT EXISTS value_date      DATE NULL;
ALTER TABLE bank_inbound_settlements    ADD COLUMN IF NOT EXISTS bank_value_date DATE NULL;

-- 004's immutability rule, with value_date added to the fields a supersession may not touch.
CREATE OR REPLACE FUNCTION reject_canonical_txn_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'bank_transactions_canonical rows are never deleted';
    END IF;
    IF OLD.status = 'SUPERSEDED' THEN
        RAISE EXCEPTION 'canonical transaction % is already SUPERSEDED and can never be modified again', OLD.transaction_id;
    END IF;
    IF NEW.status <> 'SUPERSEDED'
        OR OLD.superseded_by IS NOT NULL
        OR NEW.transaction_id IS DISTINCT FROM OLD.transaction_id
        OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
        OR NEW.statement_line_id IS DISTINCT FROM OLD.statement_line_id
        OR NEW.mapping_version IS DISTINCT FROM OLD.mapping_version
        OR NEW.transaction_date IS DISTINCT FROM OLD.transaction_date
        OR NEW.value_date IS DISTINCT FROM OLD.value_date
        OR NEW.amount IS DISTINCT FROM OLD.amount
        OR NEW.currency IS DISTINCT FROM OLD.currency
        OR NEW.category IS DISTINCT FROM OLD.category
        OR NEW.counterparty IS DISTINCT FROM OLD.counterparty
        OR NEW.created_by_principal_id IS DISTINCT FROM OLD.created_by_principal_id
        OR NEW.created_at IS DISTINCT FROM OLD.created_at
    THEN
        RAISE EXCEPTION 'canonical transaction % only permits a NULL->value supersession write, not a field edit', OLD.transaction_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- A canonical transaction's value date is its line's, never a caller's. The line is read with the tenant filter as
-- well as RLS; a line the inserting tenant cannot see leaves nothing to compare with, and only NULL passes.
CREATE OR REPLACE FUNCTION canonical_value_date_from_line() RETURNS TRIGGER AS $$
DECLARE line_value_date DATE;
BEGIN
    SELECT l.value_date INTO line_value_date
    FROM bank_statement_lines l
    WHERE l.line_id = NEW.statement_line_id AND l.tenant_id = NEW.tenant_id;
    IF NEW.value_date IS DISTINCT FROM line_value_date THEN
        RAISE EXCEPTION 'canonical transaction value_date % differs from its statement line''s %', NEW.value_date, line_value_date
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_canonical_value_date_from_line ON bank_transactions_canonical;
CREATE TRIGGER trg_canonical_value_date_from_line
    BEFORE INSERT ON bank_transactions_canonical
    FOR EACH ROW EXECUTE FUNCTION canonical_value_date_from_line();

-- An inbound settlement's bank value date is its canonical transaction's.
CREATE OR REPLACE FUNCTION inbound_settlement_value_date_from_transaction() RETURNS TRIGGER AS $$
DECLARE txn_value_date DATE;
BEGIN
    SELECT t.value_date INTO txn_value_date
    FROM bank_transactions_canonical t
    WHERE t.transaction_id = NEW.transaction_id AND t.tenant_id = NEW.tenant_id;
    IF NEW.bank_value_date IS DISTINCT FROM txn_value_date THEN
        RAISE EXCEPTION 'inbound settlement bank_value_date % differs from its transaction''s %', NEW.bank_value_date, txn_value_date
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_inbound_settlement_value_date ON bank_inbound_settlements;
CREATE TRIGGER trg_inbound_settlement_value_date
    BEFORE INSERT ON bank_inbound_settlements
    FOR EACH ROW EXECUTE FUNCTION inbound_settlement_value_date_from_transaction();

COMMIT;
