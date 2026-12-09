-- Link an envelope to the contract (and the document) it is signing.
--
-- contract_id         contract-lifecycle-svc contract_id; opaque here, not validated.
-- document_vault_id   the document-vault object sent for signature; opaque.
-- document_hash       sha256 (lower-case hex) of the document as sent. The hash of
--                     the signed artifact is a different value and lives in
--                     completion_evidence.completed_artifact_hash.
BEGIN;

ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS contract_id VARCHAR(64);
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS document_vault_id VARCHAR(128);
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS document_hash VARCHAR(64);

ALTER TABLE signature_envelopes DROP CONSTRAINT IF EXISTS signature_envelopes_document_hash_check;
ALTER TABLE signature_envelopes ADD CONSTRAINT signature_envelopes_document_hash_check
    CHECK (document_hash IS NULL OR document_hash ~ '^[0-9a-f]{64}$');

CREATE INDEX IF NOT EXISTS idx_signature_envelopes_contract
    ON signature_envelopes (tenant_id, contract_id) WHERE contract_id IS NOT NULL;

COMMIT;
