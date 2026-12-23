-- Drops only the guards; no data is changed.
DROP TRIGGER IF EXISTS trg_require_independent_ownership_verifier ON bank_account_ownership_evidence;
DROP FUNCTION IF EXISTS require_independent_ownership_verifier();
DROP TRIGGER IF EXISTS trg_reject_bank_account_creator_change ON bank_accounts;
DROP FUNCTION IF EXISTS reject_bank_account_creator_change();
