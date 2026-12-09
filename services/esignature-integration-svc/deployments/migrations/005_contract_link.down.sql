-- Reverts 005_contract_link.up.sql.
BEGIN;
DROP INDEX IF EXISTS idx_signature_envelopes_contract;
ALTER TABLE signature_envelopes DROP CONSTRAINT IF EXISTS signature_envelopes_document_hash_check;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS document_hash;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS document_vault_id;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS contract_id;
COMMIT;
