BEGIN;
DROP TRIGGER IF EXISTS trg_ip_assets_row_version ON ip_assets;
DROP TRIGGER IF EXISTS trg_legal_matters_row_version ON legal_matters;
DROP TRIGGER IF EXISTS trg_contracts_row_version ON contracts;
ALTER TABLE ip_assets DROP COLUMN IF EXISTS row_version;
ALTER TABLE legal_matters DROP COLUMN IF EXISTS row_version;
ALTER TABLE contracts DROP COLUMN IF EXISTS row_version;
DROP FUNCTION IF EXISTS bump_row_version();
COMMIT;
