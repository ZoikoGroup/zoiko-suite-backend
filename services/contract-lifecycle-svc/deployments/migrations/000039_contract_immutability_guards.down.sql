BEGIN;
DROP TRIGGER IF EXISTS trg_contract_versions_immutability ON contract_versions;
DROP FUNCTION IF EXISTS contract_versions_immutability_guard();
DROP TRIGGER IF EXISTS trg_contracts_immutability ON contracts;
DROP FUNCTION IF EXISTS contracts_immutability_guard();
COMMIT;
