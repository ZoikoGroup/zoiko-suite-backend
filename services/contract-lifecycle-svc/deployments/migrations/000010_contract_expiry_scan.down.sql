BEGIN;
DROP INDEX IF EXISTS idx_contracts_expiry_due;
DROP POLICY IF EXISTS contracts_expiry_scan ON contracts;
COMMIT;
