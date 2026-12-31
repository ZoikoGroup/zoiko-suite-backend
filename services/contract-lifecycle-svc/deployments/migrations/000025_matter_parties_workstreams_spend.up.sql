-- LEG-09: matter parties, workstreams (strategy) and legal spend links.
--
-- A party and a spend link are references carried as given: party identity is UNVERIFIED and a spend link is
-- NOT_CHECKED (approval belongs to AP and finance). Neither is edited, only ended, once. A workstream's title,
-- strategy and owner are fixed; its status moves, and its notes and status history are append-only.

BEGIN;

CREATE TABLE IF NOT EXISTS legal_matter_parties (
    party_id              TEXT        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    matter_id             TEXT        NOT NULL,
    party_type            TEXT        NOT NULL,
    role                  TEXT        NOT NULL,
    display_name          TEXT        NOT NULL,
    party_ref             TEXT,
    identity_verification TEXT        NOT NULL DEFAULT 'UNVERIFIED',
    added_by              TEXT        NOT NULL,
    added_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_on              DATE,
    ended_by              TEXT,
    ended_at              TIMESTAMPTZ,
    end_reason            TEXT,
    PRIMARY KEY (party_id, tenant_id),
    CONSTRAINT fk_party_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT ck_party_type CHECK (party_type IN ('ORGANISATION','INDIVIDUAL')),
    CONSTRAINT ck_party_role CHECK (role IN ('CLIENT','COUNTERPARTY','CLAIMANT','DEFENDANT','RESPONDENT','APPLICANT','REGULATOR','WITNESS','THIRD_PARTY','OTHER')),
    CONSTRAINT ck_party_identity CHECK (identity_verification = 'UNVERIFIED'),
    CONSTRAINT ck_party_ended CHECK ((ended_at IS NULL) = (ended_on IS NULL) AND (ended_at IS NULL) = (COALESCE(ended_by,'') = '')
        AND (ended_at IS NULL) = (COALESCE(end_reason,'') = ''))
);
CREATE INDEX IF NOT EXISTS idx_parties_matter ON legal_matter_parties (tenant_id, matter_id);

CREATE TABLE IF NOT EXISTS legal_matter_workstreams (
    workstream_id      TEXT        NOT NULL,
    tenant_id          TEXT        NOT NULL,
    matter_id          TEXT        NOT NULL,
    title              TEXT        NOT NULL,
    strategy           TEXT        NOT NULL DEFAULT '',
    owner_principal_id TEXT        NOT NULL,
    status             TEXT        NOT NULL DEFAULT 'PLANNED',
    created_by         TEXT        NOT NULL,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workstream_id, tenant_id),
    CONSTRAINT fk_workstream_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT ck_workstream_status CHECK (status IN ('PLANNED','ACTIVE','BLOCKED','COMPLETED','ABANDONED'))
);
CREATE INDEX IF NOT EXISTS idx_workstreams_matter ON legal_matter_workstreams (tenant_id, matter_id);

CREATE TABLE IF NOT EXISTS legal_matter_workstream_notes (
    note_id       TEXT        NOT NULL,
    tenant_id     TEXT        NOT NULL,
    matter_id     TEXT        NOT NULL,
    workstream_id TEXT        NOT NULL,
    body          TEXT        NOT NULL,
    added_by      TEXT        NOT NULL,
    added_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (note_id, tenant_id),
    CONSTRAINT fk_note_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT fk_note_workstream FOREIGN KEY (workstream_id, tenant_id) REFERENCES legal_matter_workstreams (workstream_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_workstream_notes ON legal_matter_workstream_notes (tenant_id, matter_id);

CREATE TABLE IF NOT EXISTS legal_matter_workstream_history (
    change_id     TEXT        NOT NULL,
    tenant_id     TEXT        NOT NULL,
    matter_id     TEXT        NOT NULL,
    workstream_id TEXT        NOT NULL,
    from_status   TEXT,
    to_status     TEXT        NOT NULL,
    reason        TEXT        NOT NULL DEFAULT '',
    changed_by    TEXT        NOT NULL,
    changed_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (change_id, tenant_id),
    CONSTRAINT fk_history_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT fk_history_workstream FOREIGN KEY (workstream_id, tenant_id) REFERENCES legal_matter_workstreams (workstream_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_workstream_history ON legal_matter_workstream_history (tenant_id, matter_id);

CREATE TABLE IF NOT EXISTS legal_matter_spend_links (
    link_id      TEXT          NOT NULL,
    tenant_id    TEXT          NOT NULL,
    matter_id    TEXT          NOT NULL,
    kind         TEXT          NOT NULL,
    reference    TEXT          NOT NULL,
    amount       NUMERIC(20,4) NOT NULL,
    currency     TEXT          NOT NULL,
    description  TEXT          NOT NULL DEFAULT '',
    verification TEXT          NOT NULL DEFAULT 'NOT_CHECKED',
    added_by     TEXT          NOT NULL,
    added_at     TIMESTAMPTZ   NOT NULL DEFAULT now(),
    ended_by     TEXT,
    ended_at     TIMESTAMPTZ,
    end_reason   TEXT,
    PRIMARY KEY (link_id, tenant_id),
    CONSTRAINT fk_spend_matter FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT ck_spend_kind CHECK (kind IN ('BUDGET','PURCHASE_ORDER','AP_INVOICE')),
    CONSTRAINT ck_spend_amount CHECK (amount > 0),
    CONSTRAINT ck_spend_verification CHECK (verification = 'NOT_CHECKED'),
    CONSTRAINT ck_spend_ended CHECK ((ended_at IS NULL) = (COALESCE(ended_by,'') = '') AND (ended_at IS NULL) = (COALESCE(end_reason,'') = ''))
);
CREATE INDEX IF NOT EXISTS idx_spend_links_matter ON legal_matter_spend_links (tenant_id, matter_id);

-- Rows are never deleted. A party or spend link may only be ended, once; a workstream may only change status, and
-- not out of a final one; notes and history never change.
CREATE OR REPLACE FUNCTION legal_matter_work_guard() RETURNS trigger AS $$
DECLARE ending TEXT[] := ARRAY['ended_on','ended_by','ended_at','end_reason'];
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME IN ('legal_matter_parties','legal_matter_spend_links') THEN
        IF (to_jsonb(OLD) ->> 'ended_at') IS NOT NULL OR (to_jsonb(NEW) - ending) IS DISTINCT FROM (to_jsonb(OLD) - ending) THEN
            RAISE EXCEPTION '%: a row cannot be edited, only ended once', TG_TABLE_NAME;
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'legal_matter_workstreams' THEN
        IF (to_jsonb(OLD) ->> 'status') IN ('COMPLETED','ABANDONED')
           OR (to_jsonb(NEW) - ARRAY['status','updated_at']) IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['status','updated_at']) THEN
            RAISE EXCEPTION 'legal_matter_workstreams: only the status of an unfinished workstream can change';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['legal_matter_parties','legal_matter_workstreams','legal_matter_workstream_notes',
                             'legal_matter_workstream_history','legal_matter_spend_links'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION legal_matter_work_guard()', t, t);
        -- An archived matter is fully read-only (000015).
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_archived ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_archived BEFORE INSERT OR UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION legal_matter_archived_guard()', t, t);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t || '_tenant_isolation', t);
    END LOOP;
END $$;

COMMIT;
