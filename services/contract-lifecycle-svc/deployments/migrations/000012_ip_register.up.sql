-- LEG-11 Intellectual Property register.
--
-- A register of the IP a legal entity owns or has disposed of: what it is, where it is filed or registered, when it
-- expires, the renewal and maintenance deadlines that keep it alive, licences in and out, and the evidence behind
-- each fact. Whether a registration number really exists at the IP office is NOT checked (no registry adapter
-- exists): the register carries it as given and says so. Every command is written to an append-only history.

CREATE TABLE IF NOT EXISTS ip_assets (
    asset_id         TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    legal_entity_id  TEXT        NOT NULL,
    ip_type          TEXT        NOT NULL,
    title            TEXT        NOT NULL,
    description      TEXT        NOT NULL DEFAULT '',
    jurisdiction     TEXT        NOT NULL DEFAULT '',
    -- UNREGISTERED: a right that needs no filing (copyright, trade secret, unfiled mark). PENDING: filed, not granted.
    status           TEXT        NOT NULL DEFAULT 'UNREGISTERED',
    application_no   TEXT,
    filed_on         DATE,
    registration_no  TEXT,
    registered_on    DATE,
    expires_on       DATE,
    abandoned_on     DATE,
    abandon_reason   TEXT,
    assignee         TEXT,
    assigned_on      DATE,
    assignment_ref   TEXT,
    created_by       TEXT        NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (asset_id, tenant_id),
    CONSTRAINT ck_ip_type CHECK (ip_type IN ('PATENT','TRADEMARK','COPYRIGHT','DESIGN','DOMAIN','TRADE_SECRET','OTHER')),
    CONSTRAINT ck_ip_status CHECK (status IN ('UNREGISTERED','PENDING','REGISTERED','ABANDONED','ASSIGNED_OUT')),
    CONSTRAINT ck_ip_registered CHECK (status <> 'REGISTERED' OR (COALESCE(registration_no,'') <> '' AND registered_on IS NOT NULL)),
    CONSTRAINT ck_ip_pending CHECK (status <> 'PENDING' OR COALESCE(application_no,'') <> ''),
    CONSTRAINT ck_ip_assigned CHECK (status <> 'ASSIGNED_OUT' OR (COALESCE(assignee,'') <> '' AND assigned_on IS NOT NULL AND COALESCE(assignment_ref,'') <> '')),
    CONSTRAINT ck_ip_abandoned CHECK (status <> 'ABANDONED' OR (abandoned_on IS NOT NULL AND COALESCE(abandon_reason,'') <> '')),
    CONSTRAINT ck_ip_expiry CHECK (expires_on IS NULL OR registered_on IS NULL OR expires_on >= registered_on)
);
CREATE INDEX IF NOT EXISTS idx_ip_assets_entity ON ip_assets (tenant_id, legal_entity_id, status);

CREATE TABLE IF NOT EXISTS ip_asset_deadlines (
    deadline_id  TEXT        NOT NULL,
    tenant_id    TEXT        NOT NULL,
    asset_id     TEXT        NOT NULL,
    kind         TEXT        NOT NULL,
    title        TEXT        NOT NULL,
    due_date     DATE        NOT NULL,
    -- What fixed the date: the statute, the office's notice, the licence term.
    basis        TEXT        NOT NULL,
    status       TEXT        NOT NULL DEFAULT 'OPEN',
    completed_on DATE,
    completed_by TEXT,
    evidence_ref TEXT,
    created_by   TEXT        NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (deadline_id, tenant_id),
    CONSTRAINT ck_ipd_kind CHECK (kind IN ('RENEWAL','MAINTENANCE_FEE','OFFICE_ACTION','OTHER')),
    CONSTRAINT ck_ipd_status CHECK (status IN ('OPEN','COMPLETED')),
    CONSTRAINT ck_ipd_done CHECK (status <> 'COMPLETED' OR (completed_on IS NOT NULL AND completed_by IS NOT NULL AND COALESCE(evidence_ref,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_ipd_asset ON ip_asset_deadlines (tenant_id, asset_id, due_date);
CREATE INDEX IF NOT EXISTS idx_ipd_due ON ip_asset_deadlines (tenant_id, due_date) WHERE status = 'OPEN';

CREATE TABLE IF NOT EXISTS ip_licences (
    licence_id         TEXT        NOT NULL,
    tenant_id          TEXT        NOT NULL,
    asset_id           TEXT        NOT NULL,
    -- OUT: the entity licenses its IP to someone. IN: someone licenses their IP to the entity.
    direction          TEXT        NOT NULL,
    counterparty_name  TEXT        NOT NULL,
    contract_id        TEXT,
    territory          TEXT        NOT NULL,
    field_of_use       TEXT        NOT NULL DEFAULT '',
    exclusive          BOOLEAN     NOT NULL DEFAULT FALSE,
    starts_on          DATE        NOT NULL,
    ends_on            DATE,
    terminated_on      DATE,
    terminated_by      TEXT,
    termination_reason TEXT,
    created_by         TEXT        NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (licence_id, tenant_id),
    CONSTRAINT ck_ipl_direction CHECK (direction IN ('IN','OUT')),
    CONSTRAINT ck_ipl_dates CHECK (ends_on IS NULL OR ends_on >= starts_on),
    CONSTRAINT ck_ipl_term CHECK ((terminated_on IS NULL) = (COALESCE(terminated_by,'') = '')
                                  AND (terminated_on IS NULL OR COALESCE(termination_reason,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_ipl_asset ON ip_licences (tenant_id, asset_id);

CREATE TABLE IF NOT EXISTS ip_evidence (
    evidence_id  TEXT        NOT NULL,
    tenant_id    TEXT        NOT NULL,
    asset_id     TEXT        NOT NULL,
    -- A document-vault reference carried as given: it is not checked against document-vault-svc.
    document_ref TEXT        NOT NULL,
    description  TEXT        NOT NULL DEFAULT '',
    added_by     TEXT        NOT NULL,
    added_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (evidence_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_ip_evidence_asset ON ip_evidence (tenant_id, asset_id);

CREATE TABLE IF NOT EXISTS ip_events (
    event_id    TEXT        NOT NULL,
    tenant_id   TEXT        NOT NULL,
    asset_id    TEXT        NOT NULL,
    event_type  TEXT        NOT NULL,
    actor_id    TEXT        NOT NULL,
    detail      JSONB       NOT NULL DEFAULT '{}'::jsonb,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_ip_events ON ip_events (tenant_id, asset_id, occurred_at);

CREATE OR REPLACE FUNCTION ip_register_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME = 'ip_assets' THEN
        IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.ip_type IS DISTINCT FROM OLD.ip_type
           OR NEW.created_by IS DISTINCT FROM OLD.created_by OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
            RAISE EXCEPTION 'ip_assets: the owning entity and type of an asset cannot be edited';
        END IF;
        IF OLD.status IN ('ABANDONED','ASSIGNED_OUT') THEN
            RAISE EXCEPTION 'ip_assets: an abandoned or assigned-out asset is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'ip_asset_deadlines' THEN
        IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.due_date IS DISTINCT FROM OLD.due_date
           OR NEW.basis IS DISTINCT FROM OLD.basis OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'ip_asset_deadlines: a deadline''s kind, date and basis cannot be edited';
        END IF;
        IF OLD.status = 'COMPLETED' THEN
            RAISE EXCEPTION 'ip_asset_deadlines: a completed deadline is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'ip_licences' THEN
        IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.direction IS DISTINCT FROM OLD.direction
           OR NEW.counterparty_name IS DISTINCT FROM OLD.counterparty_name OR NEW.territory IS DISTINCT FROM OLD.territory
           OR NEW.exclusive IS DISTINCT FROM OLD.exclusive OR NEW.starts_on IS DISTINCT FROM OLD.starts_on
           OR NEW.ends_on IS DISTINCT FROM OLD.ends_on OR NEW.contract_id IS DISTINCT FROM OLD.contract_id
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'ip_licences: the terms of a licence cannot be edited, only terminated';
        END IF;
        IF OLD.terminated_on IS NOT NULL THEN
            RAISE EXCEPTION 'ip_licences: a terminated licence is final';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['ip_assets','ip_asset_deadlines','ip_licences','ip_evidence','ip_events'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION ip_register_guard()', t, t);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t || '_tenant_isolation', t);
    END LOOP;
END $$;
