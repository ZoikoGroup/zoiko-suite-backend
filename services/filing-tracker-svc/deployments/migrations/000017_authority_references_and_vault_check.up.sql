-- ZS-LEG-DEC-055 L14 and S8.
--   * permit_authority_references: append-only record of a reference an authority issued (permit number, submission
--     reference, or OTHER with a free-text label), with issuing authority, jurisdiction, date and evidence. A reference
--     never proves a grant (proves_grant is held false by a CHECK) and is always UNVERIFIED: no authority adapter exists.
--   * permit_evidence_verifications gains the vault object version, the digest recomputed from the fetched object and the
--     check result. A new VERIFIED row must carry a version and a valid recomputed digest. Rows written before this
--     migration are not touched and not re-labelled (the constraint is NOT VALID, so it binds new rows only).
BEGIN;

CREATE TABLE IF NOT EXISTS permit_authority_references (
    reference_id        TEXT        NOT NULL,
    tenant_id           TEXT        NOT NULL,
    permit_id           TEXT        NOT NULL,
    issuing_authority   TEXT        NOT NULL,
    reference_type      TEXT        NOT NULL,
    reference_label     TEXT,
    reference_value     TEXT        NOT NULL,
    jurisdiction_id     TEXT        NOT NULL,
    reference_date      DATE        NOT NULL,
    evidence_ref        TEXT        NOT NULL,
    evidence_digest     TEXT,
    verification_status TEXT        NOT NULL DEFAULT 'UNVERIFIED',
    proves_grant        BOOLEAN     NOT NULL DEFAULT false,
    recorded_by         TEXT        NOT NULL,
    recorded_at         TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (reference_id, tenant_id),
    CONSTRAINT ck_par_type   CHECK (reference_type IN ('PERMIT_NUMBER','SUBMISSION_REFERENCE','OTHER')),
    CONSTRAINT ck_par_label  CHECK ((reference_type = 'OTHER' AND COALESCE(reference_label,'') <> '') OR (reference_type <> 'OTHER' AND reference_label IS NULL)),
    CONSTRAINT ck_par_digest CHECK (evidence_digest IS NULL OR evidence_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_par_unverified CHECK (verification_status = 'UNVERIFIED'),
    CONSTRAINT ck_par_not_grant  CHECK (proves_grant = false)
);
CREATE INDEX IF NOT EXISTS idx_par_permit ON permit_authority_references (tenant_id, permit_id, recorded_at);

ALTER TABLE permit_authority_references ENABLE ROW LEVEL SECURITY;
ALTER TABLE permit_authority_references FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS permit_authority_references_tenant_isolation ON permit_authority_references;
CREATE POLICY permit_authority_references_tenant_isolation ON permit_authority_references FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
DROP TRIGGER IF EXISTS trg_permit_authority_references_guard ON permit_authority_references;
CREATE TRIGGER trg_permit_authority_references_guard BEFORE UPDATE OR DELETE ON permit_authority_references
    FOR EACH ROW EXECUTE FUNCTION permit_guard();

ALTER TABLE permit_evidence_verifications ADD COLUMN IF NOT EXISTS vault_object_version TEXT;
ALTER TABLE permit_evidence_verifications ADD COLUMN IF NOT EXISTS vault_digest         TEXT;
ALTER TABLE permit_evidence_verifications ADD COLUMN IF NOT EXISTS check_result         TEXT;
ALTER TABLE permit_evidence_verifications DROP CONSTRAINT IF EXISTS ck_pev_vault_check;
ALTER TABLE permit_evidence_verifications ADD CONSTRAINT ck_pev_vault_check CHECK (
    status <> 'VERIFIED' OR (COALESCE(vault_object_version,'') <> '' AND vault_digest ~ '^[0-9a-f]{64}$' AND check_result = 'VERIFIED')
) NOT VALID;

COMMIT;
