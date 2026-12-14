-- Contract metadata the Legal & Contracts register needs and the model lacked.
--
-- jurisdiction          governing-law / jurisdiction code, e.g. GB, US-DE. Free
--                       code, normalised to upper case; not validated against a
--                       registry (no jurisdiction registry exists in this repo).
-- template_id           opaque id of the clause-template-svc template the
--                       contract was drafted from; not validated here.
-- document_hash         sha256 (lower-case hex) of the executed document, set at
--                       execution next to document_vault_id. It is evidence the
--                       caller supplies; nothing re-reads the vault object.
-- auto_renew            whether the contract renews unless notice is given.
-- renewal_notice_days   days before effective_to by which notice must be given.
BEGIN;

ALTER TABLE contracts ADD COLUMN IF NOT EXISTS jurisdiction TEXT;
ALTER TABLE contracts ADD COLUMN IF NOT EXISTS template_id TEXT;
ALTER TABLE contracts ADD COLUMN IF NOT EXISTS document_hash TEXT;
ALTER TABLE contracts ADD COLUMN IF NOT EXISTS auto_renew BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE contracts ADD COLUMN IF NOT EXISTS renewal_notice_days INTEGER;

ALTER TABLE contracts DROP CONSTRAINT IF EXISTS contracts_document_hash_check;
ALTER TABLE contracts ADD CONSTRAINT contracts_document_hash_check
    CHECK (document_hash IS NULL OR document_hash ~ '^[0-9a-f]{64}$');

ALTER TABLE contracts DROP CONSTRAINT IF EXISTS contracts_renewal_notice_days_check;
ALTER TABLE contracts ADD CONSTRAINT contracts_renewal_notice_days_check
    CHECK (renewal_notice_days IS NULL OR (renewal_notice_days >= 0 AND renewal_notice_days <= 730));

CREATE INDEX IF NOT EXISTS idx_contracts_jurisdiction ON contracts (tenant_id, jurisdiction);

COMMIT;
