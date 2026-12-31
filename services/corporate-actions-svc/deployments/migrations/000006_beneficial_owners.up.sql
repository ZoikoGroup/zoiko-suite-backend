-- LEG-03 beneficial-owner declarations.
--
-- A declaration names who ultimately owns or controls a legal entity. It is a recorded CLAIM: it becomes CONFIRMED
-- only with an evidence reference and a second person. The register never decides who the beneficial owner is; it
-- records declarations and compares them with the cap table. Sanctions screening is not integrated, so the status
-- column is fixed at NOT_CONNECTED and no API can set it. A declaration is never edited or deleted: the lifecycle
-- columns move DECLARED -> CONFIRMED -> CEASED and the facts stay as declared.

CREATE TABLE IF NOT EXISTS beneficial_owner_declarations (
    ubo_id                      TEXT         NOT NULL,
    tenant_id                   TEXT         NOT NULL,
    legal_entity_id             TEXT         NOT NULL,
    owner_type                  TEXT         NOT NULL,
    owner_name                  TEXT         NOT NULL,
    -- The holder id in the share register this declaration refers to, when the owner holds shares directly.
    source_holder_id            TEXT,
    ownership_percentage        NUMERIC(7,4),
    control_type                TEXT         NOT NULL,
    basis                       TEXT         NOT NULL DEFAULT '',
    status                      TEXT         NOT NULL DEFAULT 'DECLARED',
    evidence_ref                TEXT,
    sanctions_screening_status  TEXT         NOT NULL DEFAULT 'NOT_CONNECTED',
    declared_by                 TEXT         NOT NULL,
    declared_at                 TIMESTAMPTZ  NOT NULL DEFAULT now(),
    confirmed_by                TEXT,
    confirmed_at                TIMESTAMPTZ,
    ceased_by                   TEXT,
    ceased_at                   TIMESTAMPTZ,
    ceased_on                   DATE,
    cease_reason                TEXT,
    PRIMARY KEY (ubo_id, tenant_id),
    CONSTRAINT ck_ubo_owner_type CHECK (owner_type IN ('PERSON', 'ENTITY')),
    CONSTRAINT ck_ubo_control_type CHECK (control_type IN ('SHARES', 'VOTING_RIGHTS', 'BOARD_APPOINTMENT', 'OTHER_CONTROL')),
    CONSTRAINT ck_ubo_status CHECK (status IN ('DECLARED', 'CONFIRMED', 'CEASED')),
    CONSTRAINT ck_ubo_percentage CHECK (ownership_percentage IS NULL OR (ownership_percentage >= 0 AND ownership_percentage <= 100)),
    CONSTRAINT ck_ubo_screening CHECK (sanctions_screening_status = 'NOT_CONNECTED'),
    CONSTRAINT ck_ubo_confirmed_evidence CHECK (status = 'DECLARED' OR status = 'CEASED' OR COALESCE(evidence_ref, '') <> ''),
    CONSTRAINT ck_ubo_ceased CHECK (status <> 'CEASED' OR (ceased_on IS NOT NULL AND COALESCE(cease_reason, '') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_ubo_entity ON beneficial_owner_declarations (tenant_id, legal_entity_id, status);

CREATE OR REPLACE FUNCTION beneficial_owner_append_only() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'beneficial_owner_declarations is append-only: rows cannot be deleted';
    END IF;
    IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
       OR NEW.owner_type IS DISTINCT FROM OLD.owner_type
       OR NEW.owner_name IS DISTINCT FROM OLD.owner_name
       OR NEW.source_holder_id IS DISTINCT FROM OLD.source_holder_id
       OR NEW.ownership_percentage IS DISTINCT FROM OLD.ownership_percentage
       OR NEW.control_type IS DISTINCT FROM OLD.control_type
       OR NEW.basis IS DISTINCT FROM OLD.basis
       OR NEW.declared_by IS DISTINCT FROM OLD.declared_by
       OR NEW.declared_at IS DISTINCT FROM OLD.declared_at THEN
        RAISE EXCEPTION 'beneficial_owner_declarations: the facts of a declaration cannot be edited; cease it and declare again';
    END IF;
    IF OLD.status = 'CEASED' THEN
        RAISE EXCEPTION 'beneficial_owner_declarations: a ceased declaration is final';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_beneficial_owner_append_only ON beneficial_owner_declarations;
CREATE TRIGGER trg_beneficial_owner_append_only BEFORE UPDATE OR DELETE ON beneficial_owner_declarations
    FOR EACH ROW EXECUTE FUNCTION beneficial_owner_append_only();

ALTER TABLE beneficial_owner_declarations ENABLE ROW LEVEL SECURITY;
ALTER TABLE beneficial_owner_declarations FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS beneficial_owner_tenant_isolation ON beneficial_owner_declarations;
CREATE POLICY beneficial_owner_tenant_isolation ON beneficial_owner_declarations FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
