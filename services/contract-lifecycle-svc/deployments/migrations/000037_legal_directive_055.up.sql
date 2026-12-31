-- ZS-LEG-DEC-055 (23 Dec 2026), service part in contract-lifecycle-svc. No row is seeded and nothing is backfilled as verified.
--
--   L9/L10  retirement of an APPROVED IP review policy by exception records the signed risk acceptance (who accepted,
--           the signed reference, the expiry, the compensating controls). It is stored as evidence; it is NOT verified here.
--   S10     a pack constraint records what the jurisdiction-rules-svc lookup said when it was certified. Rows certified
--           before this migration were never looked up and stay NOT_CHECKED; nothing marks them verified.
--   L17     historical execution evidence intake: UNVERIFIED by construction, quarantined until an independent review,
--           never a claim of valid execution (the CHECKs below make that impossible to store).
--   L23     an import by source reference stores the content hash that was checked against the Vault.
BEGIN;

ALTER TABLE ip_review_policies ADD COLUMN IF NOT EXISTS retirement_risk_acceptance JSONB;

ALTER TABLE ip_review_pack_constraints ADD COLUMN IF NOT EXISTS pack_lookup_status TEXT NOT NULL DEFAULT 'NOT_CHECKED';
ALTER TABLE ip_review_pack_constraints ADD COLUMN IF NOT EXISTS pack_lookup_detail JSONB;
ALTER TABLE ip_review_pack_constraints ADD COLUMN IF NOT EXISTS pack_lookup_at TIMESTAMPTZ;
ALTER TABLE ip_review_pack_constraints DROP CONSTRAINT IF EXISTS ck_irpc_pack_lookup;
ALTER TABLE ip_review_pack_constraints ADD CONSTRAINT ck_irpc_pack_lookup CHECK (pack_lookup_status IN ('NOT_CHECKED','VERIFIED'));

ALTER TABLE contract_jurisdiction_profiles ADD COLUMN IF NOT EXISTS import_source_sha256 TEXT;

CREATE TABLE IF NOT EXISTS contract_historical_evidence (
    evidence_id            TEXT        NOT NULL,
    tenant_id              TEXT        NOT NULL,
    contract_id            TEXT        NOT NULL,
    legal_entity_id        TEXT        NOT NULL,
    source_reference       TEXT        NOT NULL,
    document_ref           TEXT,
    document_sha256        TEXT,
    document_check         TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    executed_on_stated     TEXT,
    description            TEXT        NOT NULL,
    provenance             TEXT        NOT NULL DEFAULT 'HISTORICAL_UNVERIFIED',
    verification_status    TEXT        NOT NULL DEFAULT 'UNVERIFIED',
    claims_valid_execution BOOLEAN     NOT NULL DEFAULT FALSE,
    quarantine_status      TEXT        NOT NULL DEFAULT 'QUARANTINED',
    intaken_by             TEXT        NOT NULL,
    intaken_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    reviewed_by            TEXT,
    reviewed_at            TIMESTAMPTZ,
    review_note            TEXT,
    row_version            BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (evidence_id, tenant_id),
    CONSTRAINT ck_che_provenance CHECK (provenance = 'HISTORICAL_UNVERIFIED'),
    CONSTRAINT ck_che_unverified CHECK (verification_status = 'UNVERIFIED'),
    CONSTRAINT ck_che_no_claim CHECK (claims_valid_execution = FALSE),
    CONSTRAINT ck_che_quarantine CHECK (quarantine_status IN ('QUARANTINED','RELEASED_UNVERIFIED','REJECTED')),
    CONSTRAINT ck_che_check CHECK (document_check IN ('NOT_CHECKED','VERIFIED')),
    CONSTRAINT ck_che_source CHECK (btrim(source_reference) <> '' AND btrim(description) <> ''),
    CONSTRAINT ck_che_review CHECK (
        (quarantine_status = 'QUARANTINED' AND reviewed_by IS NULL)
     OR (quarantine_status <> 'QUARANTINED' AND reviewed_by IS NOT NULL AND reviewed_at IS NOT NULL
         AND lower(btrim(reviewed_by)) <> lower(btrim(intaken_by))))
);
CREATE INDEX IF NOT EXISTS idx_che_contract ON contract_historical_evidence (tenant_id, contract_id, intaken_at);

CREATE OR REPLACE FUNCTION contract_historical_evidence_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'contract_historical_evidence rows are never deleted';
    END IF;
    IF NEW.evidence_id IS DISTINCT FROM OLD.evidence_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
       OR NEW.source_reference IS DISTINCT FROM OLD.source_reference OR NEW.document_ref IS DISTINCT FROM OLD.document_ref
       OR NEW.document_sha256 IS DISTINCT FROM OLD.document_sha256 OR NEW.executed_on_stated IS DISTINCT FROM OLD.executed_on_stated
       OR NEW.description IS DISTINCT FROM OLD.description OR NEW.intaken_by IS DISTINCT FROM OLD.intaken_by
       OR NEW.intaken_at IS DISTINCT FROM OLD.intaken_at THEN
        RAISE EXCEPTION 'contract_historical_evidence: intake content is immutable';
    END IF;
    IF OLD.quarantine_status <> 'QUARANTINED' THEN
        RAISE EXCEPTION 'contract_historical_evidence: a reviewed record is final';
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_che_guard ON contract_historical_evidence;
CREATE TRIGGER trg_che_guard BEFORE UPDATE OR DELETE ON contract_historical_evidence
    FOR EACH ROW EXECUTE FUNCTION contract_historical_evidence_guard();

ALTER TABLE contract_historical_evidence ENABLE ROW LEVEL SECURITY;
ALTER TABLE contract_historical_evidence FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS contract_historical_evidence_tenant_isolation ON contract_historical_evidence;
CREATE POLICY contract_historical_evidence_tenant_isolation ON contract_historical_evidence FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
