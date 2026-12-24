-- Rollback of 015. Refused while any bank value date is stored: dropping the columns would destroy bank evidence the
-- statement lines are immutable to protect (and the settlements downstream services read). Roll back only before any
-- statement with value dates has been ingested; otherwise fix forward.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
DECLARE lines_n bigint; txns_n bigint; settlements_n bigint;
BEGIN
    -- Counted as the table owner across every tenant: RLS is bypassed only for the owner when FORCE is off, so it is
    -- lifted for the count and restored below.
    ALTER TABLE bank_statement_lines NO FORCE ROW LEVEL SECURITY;
    ALTER TABLE bank_transactions_canonical NO FORCE ROW LEVEL SECURITY;
    ALTER TABLE bank_inbound_settlements NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO lines_n FROM bank_statement_lines WHERE value_date IS NOT NULL;
    SELECT count(*) INTO txns_n FROM bank_transactions_canonical WHERE value_date IS NOT NULL;
    SELECT count(*) INTO settlements_n FROM bank_inbound_settlements WHERE bank_value_date IS NOT NULL;
    ALTER TABLE bank_statement_lines FORCE ROW LEVEL SECURITY;
    ALTER TABLE bank_transactions_canonical FORCE ROW LEVEL SECURITY;
    ALTER TABLE bank_inbound_settlements FORCE ROW LEVEL SECURITY;
    IF lines_n + txns_n + settlements_n > 0 THEN
        RAISE EXCEPTION '015 down refused: % statement line(s), % canonical transaction(s) and % inbound settlement(s) carry a bank value date; dropping it would destroy bank evidence',
            lines_n, txns_n, settlements_n;
    END IF;
END $$;

DROP TRIGGER IF EXISTS trg_inbound_settlement_value_date ON bank_inbound_settlements;
DROP FUNCTION IF EXISTS inbound_settlement_value_date_from_transaction();
DROP TRIGGER IF EXISTS trg_canonical_value_date_from_line ON bank_transactions_canonical;
DROP FUNCTION IF EXISTS canonical_value_date_from_line();

-- 004's immutability rule, as it was.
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

ALTER TABLE bank_inbound_settlements    DROP COLUMN IF EXISTS bank_value_date;
ALTER TABLE bank_transactions_canonical DROP COLUMN IF EXISTS value_date;
ALTER TABLE bank_statement_lines        DROP COLUMN IF EXISTS value_date;

COMMIT;
