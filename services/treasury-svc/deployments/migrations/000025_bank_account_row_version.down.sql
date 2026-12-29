DROP TRIGGER IF EXISTS trg_bump_bank_account_row_version ON bank_accounts;
DROP FUNCTION IF EXISTS bump_bank_account_row_version();
ALTER TABLE bank_accounts DROP COLUMN IF EXISTS row_version;
