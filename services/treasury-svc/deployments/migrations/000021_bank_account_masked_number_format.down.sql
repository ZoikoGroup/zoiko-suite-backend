-- Drops only the guard; no data is changed.
DROP TRIGGER IF EXISTS trg_require_masked_account_number ON bank_accounts;
DROP FUNCTION IF EXISTS require_masked_account_number();
