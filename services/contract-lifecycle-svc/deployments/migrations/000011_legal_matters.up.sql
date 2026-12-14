-- LEG-09 Legal Matter / Case (ZoikoSuite Legal, Corporate Governance & Contract Lifecycle spec, s11).
--
-- A matter owns its metadata, counsel, issues, deadlines, restricted evidence links, privilege class, settlement
-- and closure. It does NOT own legal holds: a hold request creates a DRAFT hold in retention-registry-svc, which
-- owns hold semantics. Every command is written to an append-only event history, so closing or reopening a matter
-- never removes what came before.

CREATE TABLE IF NOT EXISTS legal_matters (
    matter_id         TEXT        NOT NULL,
    tenant_id         TEXT        NOT NULL,
    legal_entity_id   TEXT        NOT NULL,
    matter_type       TEXT        NOT NULL,
    title             TEXT        NOT NULL,
    description       TEXT        NOT NULL DEFAULT '',
    -- Court, tribunal, regulator or other forum, and its jurisdiction, as given.
    forum             TEXT        NOT NULL DEFAULT '',
    jurisdiction      TEXT        NOT NULL DEFAULT '',
    status            TEXT        NOT NULL DEFAULT 'OPEN',
    privilege_class   TEXT        NOT NULL DEFAULT 'STANDARD',
    -- Optional links to the intake request and to a contract in this service.
    intake_ref        TEXT,
    contract_id       TEXT,
    opened_by         TEXT        NOT NULL,
    opened_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    settlement_ref    TEXT,
    settlement_amount NUMERIC(20,4),
    settlement_currency TEXT,
    settlement_date   DATE,
    settlement_by     TEXT,
    closed_by         TEXT,
    closed_at         TIMESTAMPTZ,
    close_basis       TEXT,
    reopen_count      INT         NOT NULL DEFAULT 0,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (matter_id, tenant_id),
    CONSTRAINT ck_matter_type CHECK (matter_type IN ('LITIGATION','REGULATORY','EMPLOYMENT','IP','COMMERCIAL','ADVISORY','OTHER')),
    CONSTRAINT ck_matter_status CHECK (status IN ('OPEN','ACTIVE','SETTLING','CLOSED')),
    CONSTRAINT ck_matter_privilege CHECK (privilege_class IN ('STANDARD','CONFIDENTIAL','PRIVILEGED')),
    CONSTRAINT ck_matter_closed CHECK ((status = 'CLOSED') = (closed_at IS NOT NULL AND COALESCE(close_basis,'') <> '')),
    CONSTRAINT ck_matter_settlement_amount CHECK (settlement_amount IS NULL OR settlement_amount >= 0)
);
CREATE INDEX IF NOT EXISTS idx_matters_entity ON legal_matters (tenant_id, legal_entity_id, status);

CREATE TABLE IF NOT EXISTS legal_matter_counsel (
    counsel_id    TEXT        NOT NULL,
    tenant_id     TEXT        NOT NULL,
    matter_id     TEXT        NOT NULL,
    kind          TEXT        NOT NULL,
    display_name  TEXT        NOT NULL,
    -- The principal this counsel acts as in the console, if any. Access to a restricted matter follows it.
    principal_id  TEXT,
    access_from   DATE        NOT NULL,
    -- External counsel's access is bounded in time and scope.
    access_until  DATE,
    scope         TEXT        NOT NULL DEFAULT '',
    assigned_by   TEXT        NOT NULL,
    assigned_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (counsel_id, tenant_id),
    CONSTRAINT fk_counsel_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT ck_counsel_kind CHECK (kind IN ('INTERNAL','EXTERNAL')),
    CONSTRAINT ck_counsel_window CHECK (access_until IS NULL OR access_until >= access_from),
    CONSTRAINT ck_counsel_external_bounded CHECK (kind = 'INTERNAL' OR (access_until IS NOT NULL AND scope <> ''))
);
CREATE INDEX IF NOT EXISTS idx_counsel_matter ON legal_matter_counsel (tenant_id, matter_id);
CREATE INDEX IF NOT EXISTS idx_counsel_principal ON legal_matter_counsel (tenant_id, principal_id) WHERE principal_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS legal_matter_issues (
    issue_id    TEXT        NOT NULL,
    tenant_id   TEXT        NOT NULL,
    matter_id   TEXT        NOT NULL,
    title       TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    created_by  TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (issue_id, tenant_id),
    CONSTRAINT fk_issue_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id)
);

CREATE TABLE IF NOT EXISTS legal_matter_deadlines (
    deadline_id    TEXT        NOT NULL,
    tenant_id      TEXT        NOT NULL,
    matter_id      TEXT        NOT NULL,
    title          TEXT        NOT NULL,
    due_date       DATE        NOT NULL,
    -- What set the date: a court order, rule or direction, as a reference.
    basis          TEXT        NOT NULL,
    owner_principal_id TEXT,
    status         TEXT        NOT NULL DEFAULT 'OPEN',
    completed_on   DATE,
    completed_by   TEXT,
    evidence_ref   TEXT,
    created_by     TEXT        NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (deadline_id, tenant_id),
    CONSTRAINT fk_deadline_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT ck_deadline_status CHECK (status IN ('OPEN','COMPLETED')),
    CONSTRAINT ck_deadline_completed CHECK ((status = 'COMPLETED') = (completed_on IS NOT NULL AND COALESCE(evidence_ref,'') <> '' AND completed_by IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS idx_deadlines_matter ON legal_matter_deadlines (tenant_id, matter_id, due_date);

CREATE TABLE IF NOT EXISTS legal_matter_evidence (
    evidence_id       TEXT        NOT NULL,
    tenant_id         TEXT        NOT NULL,
    matter_id         TEXT        NOT NULL,
    -- A reference into document-vault-svc, carried as given and not checked against it.
    document_ref      TEXT        NOT NULL,
    description       TEXT        NOT NULL DEFAULT '',
    added_by          TEXT        NOT NULL,
    added_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (evidence_id, tenant_id),
    CONSTRAINT fk_evidence_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id)
);

CREATE TABLE IF NOT EXISTS legal_matter_hold_requests (
    request_id        TEXT        NOT NULL,
    tenant_id         TEXT        NOT NULL,
    matter_id         TEXT        NOT NULL,
    -- The draft hold retention-registry-svc created. Empty until it answers.
    hold_id           TEXT,
    status            TEXT        NOT NULL DEFAULT 'PENDING',
    reason            TEXT        NOT NULL,
    scope_description TEXT        NOT NULL,
    authority         TEXT        NOT NULL,
    failure           TEXT,
    requested_by      TEXT        NOT NULL,
    requested_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (request_id, tenant_id),
    CONSTRAINT fk_hold_request_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT ck_hold_request_status CHECK (status IN ('PENDING','CREATED','FAILED')),
    CONSTRAINT ck_hold_request_created CHECK ((status = 'CREATED') = (COALESCE(hold_id,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_hold_requests_matter ON legal_matter_hold_requests (tenant_id, matter_id);

CREATE TABLE IF NOT EXISTS legal_matter_events (
    event_id    TEXT        NOT NULL,
    tenant_id   TEXT        NOT NULL,
    matter_id   TEXT        NOT NULL,
    event_type  TEXT        NOT NULL,
    actor_id    TEXT        NOT NULL,
    detail      JSONB       NOT NULL DEFAULT '{}'::jsonb,
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, tenant_id),
    CONSTRAINT fk_matter_event FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_matter_events ON legal_matter_events (tenant_id, matter_id, occurred_at);

CREATE OR REPLACE FUNCTION legal_matter_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME = 'legal_matters' THEN
        IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
           OR NEW.matter_type IS DISTINCT FROM OLD.matter_type
           OR NEW.opened_by IS DISTINCT FROM OLD.opened_by
           OR NEW.opened_at IS DISTINCT FROM OLD.opened_at THEN
            RAISE EXCEPTION 'legal_matters: the entity, type and opening of a matter cannot be edited';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'legal_matter_deadlines' THEN
        IF NEW.matter_id IS DISTINCT FROM OLD.matter_id OR NEW.due_date IS DISTINCT FROM OLD.due_date
           OR NEW.basis IS DISTINCT FROM OLD.basis OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'legal_matter_deadlines: a deadline''s date and basis cannot be edited';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'legal_matter_hold_requests' THEN
        IF NEW.matter_id IS DISTINCT FROM OLD.matter_id OR NEW.reason IS DISTINCT FROM OLD.reason
           OR NEW.scope_description IS DISTINCT FROM OLD.scope_description OR NEW.requested_by IS DISTINCT FROM OLD.requested_by THEN
            RAISE EXCEPTION 'legal_matter_hold_requests: a request cannot be edited, only its outcome recorded';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['legal_matters','legal_matter_deadlines','legal_matter_hold_requests'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION legal_matter_guard()', t, t);
    END LOOP;
    FOREACH t IN ARRAY ARRAY['legal_matter_counsel','legal_matter_issues','legal_matter_evidence','legal_matter_events'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION legal_matter_guard()', t, t);
    END LOOP;
    FOREACH t IN ARRAY ARRAY['legal_matters','legal_matter_counsel','legal_matter_issues','legal_matter_deadlines',
                             'legal_matter_evidence','legal_matter_hold_requests','legal_matter_events'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t || '_tenant_isolation', t);
    END LOOP;
END $$;
