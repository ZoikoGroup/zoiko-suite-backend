-- LEG-10 Permits and licences register.
--
-- The permits, licences and regulatory authorisations a legal entity must hold to operate: what each is, who
-- granted it, when it is valid, its renewal, the conditions attached to it, and any suspension or revocation.
-- Whether a permit number really exists at the authority is NOT checked (no authority adapter exists): the
-- register carries it as given and says so. Standing on a date (for example EXPIRED) is derived, never stored.
-- Every command is written to an append-only history.

CREATE TABLE IF NOT EXISTS permits (
    permit_id               TEXT        NOT NULL,
    tenant_id               TEXT        NOT NULL,
    legal_entity_id         TEXT        NOT NULL,
    permit_type             TEXT        NOT NULL,
    title                   TEXT        NOT NULL,
    authority               TEXT        NOT NULL,
    jurisdiction_id         TEXT        NOT NULL,
    -- The site, activity or scope the permit covers, as given.
    scope                   TEXT        NOT NULL DEFAULT '',
    -- APPLIED: sought, not granted. ACTIVE: granted. SUSPENDED: granted but not in force. REVOKED and
    -- SURRENDERED are final.
    status                  TEXT        NOT NULL DEFAULT 'APPLIED',
    permit_no               TEXT,
    applied_on              DATE,
    issued_on               DATE,
    valid_from              DATE,
    expires_on              DATE,
    renewal_applied_on      DATE,
    renewal_application_ref TEXT,
    status_reason           TEXT,
    status_changed_on       DATE,
    status_changed_by       TEXT,
    created_by              TEXT        NOT NULL,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (permit_id, tenant_id),
    CONSTRAINT ck_permit_type CHECK (permit_type IN ('BUSINESS_LICENCE','OPERATING_PERMIT','ENVIRONMENTAL','HEALTH_SAFETY',
        'TAX_REGISTRATION','PROFESSIONAL','DATA_PROTECTION','OTHER')),
    CONSTRAINT ck_permit_status CHECK (status IN ('APPLIED','ACTIVE','SUSPENDED','REVOKED','SURRENDERED')),
    CONSTRAINT ck_permit_granted CHECK (status = 'APPLIED' OR (COALESCE(permit_no,'') <> '' AND issued_on IS NOT NULL)),
    CONSTRAINT ck_permit_reason CHECK (status IN ('APPLIED','ACTIVE') OR (COALESCE(status_reason,'') <> ''
        AND status_changed_on IS NOT NULL AND COALESCE(status_changed_by,'') <> '')),
    CONSTRAINT ck_permit_dates CHECK (expires_on IS NULL OR valid_from IS NULL OR expires_on >= valid_from),
    CONSTRAINT ck_permit_renewal CHECK ((renewal_applied_on IS NULL) = (COALESCE(renewal_application_ref,'') = ''))
);
CREATE INDEX IF NOT EXISTS idx_permits_entity ON permits (tenant_id, legal_entity_id, status);
CREATE INDEX IF NOT EXISTS idx_permits_expiry ON permits (tenant_id, expires_on) WHERE expires_on IS NOT NULL;

CREATE TABLE IF NOT EXISTS permit_conditions (
    condition_id TEXT        NOT NULL,
    tenant_id    TEXT        NOT NULL,
    permit_id    TEXT        NOT NULL,
    description  TEXT        NOT NULL,
    -- Null for a standing condition with no date.
    due_date     DATE,
    status       TEXT        NOT NULL DEFAULT 'OPEN',
    met_on       DATE,
    met_by       TEXT,
    evidence_ref TEXT,
    created_by   TEXT        NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (condition_id, tenant_id),
    CONSTRAINT ck_pc_status CHECK (status IN ('OPEN','MET')),
    CONSTRAINT ck_pc_met CHECK (status <> 'MET' OR (met_on IS NOT NULL AND met_by IS NOT NULL AND COALESCE(evidence_ref,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_pc_permit ON permit_conditions (tenant_id, permit_id);
CREATE INDEX IF NOT EXISTS idx_pc_due ON permit_conditions (tenant_id, due_date) WHERE status = 'OPEN' AND due_date IS NOT NULL;

CREATE TABLE IF NOT EXISTS permit_evidence (
    evidence_id  TEXT        NOT NULL,
    tenant_id    TEXT        NOT NULL,
    permit_id    TEXT        NOT NULL,
    -- A document-vault reference carried as given: it is not checked against document-vault-svc.
    document_ref TEXT        NOT NULL,
    description  TEXT        NOT NULL DEFAULT '',
    added_by     TEXT        NOT NULL,
    added_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (evidence_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_permit_evidence ON permit_evidence (tenant_id, permit_id);

CREATE TABLE IF NOT EXISTS permit_events (
    event_id    TEXT        NOT NULL,
    tenant_id   TEXT        NOT NULL,
    permit_id   TEXT        NOT NULL,
    event_type  TEXT        NOT NULL,
    actor_id    TEXT        NOT NULL,
    detail      JSONB       NOT NULL DEFAULT '{}'::jsonb,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_permit_events ON permit_events (tenant_id, permit_id, occurred_at);

CREATE OR REPLACE FUNCTION permit_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME = 'permits' THEN
        IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.permit_type IS DISTINCT FROM OLD.permit_type
           OR NEW.authority IS DISTINCT FROM OLD.authority OR NEW.jurisdiction_id IS DISTINCT FROM OLD.jurisdiction_id
           OR NEW.created_by IS DISTINCT FROM OLD.created_by OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
            RAISE EXCEPTION 'permits: the entity, type, authority and jurisdiction of a permit cannot be edited';
        END IF;
        IF OLD.status IN ('REVOKED','SURRENDERED') THEN
            RAISE EXCEPTION 'permits: a revoked or surrendered permit is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'permit_conditions' THEN
        IF NEW.permit_id IS DISTINCT FROM OLD.permit_id OR NEW.description IS DISTINCT FROM OLD.description
           OR NEW.due_date IS DISTINCT FROM OLD.due_date OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'permit_conditions: a condition''s wording and date cannot be edited';
        END IF;
        IF OLD.status = 'MET' THEN
            RAISE EXCEPTION 'permit_conditions: a met condition is final';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['permits','permit_conditions','permit_evidence','permit_events'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION permit_guard()', t, t);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t || '_tenant_isolation', t);
    END LOOP;
END $$;
