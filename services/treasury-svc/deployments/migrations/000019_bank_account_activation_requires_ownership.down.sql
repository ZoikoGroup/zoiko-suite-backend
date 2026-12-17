-- Drops only the guard; account statuses are left as they are.
DROP TRIGGER IF EXISTS trg_require_ownership_evidence_for_activation ON bank_accounts;
DROP FUNCTION IF EXISTS require_ownership_evidence_for_activation();
