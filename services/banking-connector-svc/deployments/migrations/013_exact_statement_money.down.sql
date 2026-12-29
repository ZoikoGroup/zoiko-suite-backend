-- Migration: 013_exact_statement_money.down.sql
--
-- Narrowing back to NUMERIC(18,4) would ROUND every amount stored with more than four decimals, changing bank
-- evidence, and fails outright on anything at or above 1e14. So this refuses while any such value exists.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM bank_statements
               WHERE opening_balance <> round(opening_balance, 4) OR closing_balance <> round(closing_balance, 4)
                  OR abs(opening_balance) >= 1e14 OR abs(closing_balance) >= 1e14)
       OR EXISTS (SELECT 1 FROM bank_statement_lines WHERE amount <> round(amount, 4) OR abs(amount) >= 1e14)
       OR EXISTS (SELECT 1 FROM bank_transactions_canonical WHERE amount <> round(amount, 4) OR abs(amount) >= 1e14) THEN
        RAISE EXCEPTION 'refusing to narrow bank statement money to NUMERIC(18,4): values exist that it would round or cannot hold';
    END IF;
END $$;

DROP TRIGGER IF EXISTS aa_bank_transactions_canonical_money_min_scale ON bank_transactions_canonical;
DROP TRIGGER IF EXISTS aa_bank_statement_lines_money_min_scale ON bank_statement_lines;
DROP TRIGGER IF EXISTS aa_bank_statements_money_min_scale ON bank_statements;
DROP FUNCTION IF EXISTS bank_amount_min_scale();
DROP FUNCTION IF EXISTS bank_statements_money_min_scale();

ALTER TABLE bank_transactions_canonical DROP CONSTRAINT IF EXISTS bank_transactions_canonical_money_precision,
    ALTER COLUMN amount TYPE NUMERIC(18,4);
ALTER TABLE bank_statement_lines DROP CONSTRAINT IF EXISTS bank_statement_lines_money_precision,
    ALTER COLUMN amount TYPE NUMERIC(18,4);
ALTER TABLE bank_statements DROP CONSTRAINT IF EXISTS bank_statements_money_precision,
    ALTER COLUMN opening_balance TYPE NUMERIC(18,4),
    ALTER COLUMN closing_balance TYPE NUMERIC(18,4);

DROP FUNCTION IF EXISTS banking_money_min_scale(NUMERIC);

COMMIT;
