BEGIN;
ALTER TABLE contract_jurisdiction_profiles DROP CONSTRAINT IF EXISTS ck_cjp_scan_status;
ALTER TABLE contract_jurisdiction_profiles DROP COLUMN IF EXISTS scan_status;
COMMIT;
