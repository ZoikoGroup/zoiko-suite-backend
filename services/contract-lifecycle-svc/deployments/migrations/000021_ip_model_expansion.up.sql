-- LEG-11 IP model expansion: priority date, ownership history, classes, territories and encumbrances.
--
-- Everything here is a fact the register carries as given. None of it is checked against an IP office, a security
-- register or jurisdiction-rules-svc, and each table says so (office_record_check / code_check are NOT_CHECKED).
-- Every change is also written to ip_events and the outbox by the service, in the same transaction.
--
--   * priority_date, priority_country, priority_application_no on ip_assets: the earlier filing a later one claims
--     priority from. Recorded once, against the office's document. The period the claim must fall in is NOT checked.
--   * ip_ownership: who owns the asset, and since when. Append-only. The current owner is the latest row; before any
--     row exists the owner is the owning legal entity itself (nothing is invented).
--   * ip_asset_classes: Nice / Locarno / IPC / CPC classes the right covers. Terms never edited; a class is withdrawn.
--   * ip_asset_territories: where the right is claimed, filed, granted, refused or lapsed.
--   * ip_encumbrances: security interests, charges, liens, pledges. Terms never edited; an encumbrance is released
--     against evidence. An asset with an active encumbrance cannot be assigned out or abandoned.
BEGIN;

ALTER TABLE ip_assets ADD COLUMN IF NOT EXISTS priority_date           DATE;
ALTER TABLE ip_assets ADD COLUMN IF NOT EXISTS priority_country        TEXT;
ALTER TABLE ip_assets ADD COLUMN IF NOT EXISTS priority_application_no TEXT;
ALTER TABLE ip_assets DROP CONSTRAINT IF EXISTS ck_ip_priority;
ALTER TABLE ip_assets ADD CONSTRAINT ck_ip_priority CHECK (priority_date IS NULL OR
    (priority_country ~ '^[A-Z]{2}$' AND COALESCE(priority_application_no,'') <> '' AND (filed_on IS NULL OR priority_date <= filed_on)));

-- A priority claim, once recorded, is not rewritten.
CREATE OR REPLACE FUNCTION ip_priority_guard() RETURNS trigger AS $$
BEGIN
    IF OLD.priority_date IS NOT NULL AND (NEW.priority_date IS DISTINCT FROM OLD.priority_date
       OR NEW.priority_country IS DISTINCT FROM OLD.priority_country
       OR NEW.priority_application_no IS DISTINCT FROM OLD.priority_application_no) THEN
        RAISE EXCEPTION 'ip_assets: a recorded priority claim cannot be changed';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_ip_priority_guard ON ip_assets;
CREATE TRIGGER trg_ip_priority_guard BEFORE UPDATE ON ip_assets
    FOR EACH ROW EXECUTE FUNCTION ip_priority_guard();

-- Ownership history: append-only.
CREATE TABLE IF NOT EXISTS ip_ownership (
    ownership_id          TEXT        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    asset_id              TEXT        NOT NULL,
    owner_name            TEXT        NOT NULL,
    -- Set when the owner is a legal entity of this tenant. The link is carried as given, not verified.
    owner_legal_entity_id TEXT,
    basis                 TEXT        NOT NULL,
    effective_from        DATE        NOT NULL,
    contract_id           TEXT,
    evidence_ref          TEXT        NOT NULL,
    office_record_check   TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    recorded_by           TEXT        NOT NULL,
    recorded_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (ownership_id, tenant_id),
    CONSTRAINT uk_ip_ownership_date UNIQUE (tenant_id, asset_id, effective_from),
    CONSTRAINT ck_ip_ownership_basis CHECK (basis IN ('ORIGINAL','ASSIGNMENT','MERGER','OPERATION_OF_LAW','OTHER')),
    CONSTRAINT ck_ip_ownership_owner CHECK (btrim(owner_name) <> ''),
    CONSTRAINT ck_ip_ownership_evidence CHECK (btrim(evidence_ref) <> ''),
    CONSTRAINT ck_ip_ownership_check CHECK (office_record_check IN ('NOT_CHECKED'))
);
CREATE INDEX IF NOT EXISTS idx_ip_ownership_asset ON ip_ownership (tenant_id, asset_id, effective_from);

-- Classes the right covers.
CREATE TABLE IF NOT EXISTS ip_asset_classes (
    class_id        TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    asset_id        TEXT        NOT NULL,
    scheme          TEXT        NOT NULL,
    class_code      TEXT        NOT NULL,
    description     TEXT        NOT NULL,
    status          TEXT        NOT NULL DEFAULT 'ACTIVE',
    withdrawn_on    DATE,
    withdrawn_by    TEXT,
    withdraw_reason TEXT,
    created_by      TEXT        NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (class_id, tenant_id),
    CONSTRAINT ck_ip_class_scheme CHECK (scheme IN ('NICE','LOCARNO','IPC','CPC','OTHER')),
    CONSTRAINT ck_ip_class_code CHECK (btrim(class_code) <> ''),
    CONSTRAINT ck_ip_class_desc CHECK (btrim(description) <> ''),
    CONSTRAINT ck_ip_class_status CHECK (status IN ('ACTIVE','WITHDRAWN')),
    CONSTRAINT ck_ip_class_withdrawn CHECK (status <> 'WITHDRAWN' OR (withdrawn_on IS NOT NULL AND COALESCE(withdrawn_by,'') <> '' AND COALESCE(withdraw_reason,'') <> ''))
);
-- One live row per class: a withdrawn class can be taken up again, as a new row.
CREATE UNIQUE INDEX IF NOT EXISTS uk_ip_class_active ON ip_asset_classes (tenant_id, asset_id, scheme, class_code) WHERE status = 'ACTIVE';
CREATE INDEX IF NOT EXISTS idx_ip_class_asset ON ip_asset_classes (tenant_id, asset_id);

-- Territories the right is claimed, filed or granted in.
CREATE TABLE IF NOT EXISTS ip_asset_territories (
    territory_id TEXT        NOT NULL,
    tenant_id    TEXT        NOT NULL,
    asset_id     TEXT        NOT NULL,
    territory    TEXT        NOT NULL,
    status       TEXT        NOT NULL DEFAULT 'CLAIMED',
    status_on    DATE,
    reference_no TEXT,
    -- NOT_CHECKED until jurisdiction-rules-svc has been asked about the code; nothing here says the code is valid.
    code_check   TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    created_by   TEXT        NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by   TEXT,
    updated_at   TIMESTAMPTZ,
    PRIMARY KEY (territory_id, tenant_id),
    CONSTRAINT uk_ip_territory UNIQUE (tenant_id, asset_id, territory),
    CONSTRAINT ck_ip_territory_code CHECK (territory ~ '^[A-Z]{2}$'),
    CONSTRAINT ck_ip_territory_status CHECK (status IN ('CLAIMED','FILED','GRANTED','REFUSED','LAPSED')),
    CONSTRAINT ck_ip_territory_ref CHECK (status IN ('CLAIMED','REFUSED','LAPSED') OR (COALESCE(reference_no,'') <> '' AND status_on IS NOT NULL)),
    CONSTRAINT ck_ip_territory_check CHECK (code_check IN ('NOT_CHECKED','VERIFIED','UNKNOWN_TO_RULES_SERVICE'))
);
CREATE INDEX IF NOT EXISTS idx_ip_territory_asset ON ip_asset_territories (tenant_id, asset_id);

-- Encumbrances.
CREATE TABLE IF NOT EXISTS ip_encumbrances (
    encumbrance_id       TEXT        NOT NULL,
    tenant_id            TEXT        NOT NULL,
    asset_id             TEXT        NOT NULL,
    kind                 TEXT        NOT NULL,
    holder_name          TEXT        NOT NULL,
    description          TEXT        NOT NULL DEFAULT '',
    granted_on           DATE        NOT NULL,
    contract_id          TEXT,
    evidence_ref         TEXT        NOT NULL,
    -- Whether the interest is recorded at an office or security register is not checked.
    office_register_check TEXT       NOT NULL DEFAULT 'NOT_CHECKED',
    status               TEXT        NOT NULL DEFAULT 'ACTIVE',
    released_on          DATE,
    released_by          TEXT,
    release_reason       TEXT,
    release_evidence_ref TEXT,
    created_by           TEXT        NOT NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (encumbrance_id, tenant_id),
    CONSTRAINT ck_ip_enc_kind CHECK (kind IN ('SECURITY_INTEREST','CHARGE','LIEN','PLEDGE','COVENANT','OTHER')),
    CONSTRAINT ck_ip_enc_holder CHECK (btrim(holder_name) <> ''),
    CONSTRAINT ck_ip_enc_evidence CHECK (btrim(evidence_ref) <> ''),
    CONSTRAINT ck_ip_enc_status CHECK (status IN ('ACTIVE','RELEASED')),
    CONSTRAINT ck_ip_enc_check CHECK (office_register_check IN ('NOT_CHECKED')),
    CONSTRAINT ck_ip_enc_released CHECK (status <> 'RELEASED' OR (released_on IS NOT NULL AND released_on >= granted_on
        AND COALESCE(released_by,'') <> '' AND COALESCE(release_reason,'') <> '' AND COALESCE(release_evidence_ref,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_ip_enc_asset ON ip_encumbrances (tenant_id, asset_id, status);

CREATE OR REPLACE FUNCTION ip_model_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME = 'ip_ownership' THEN
        RAISE EXCEPTION 'ip_ownership is append-only: a change of owner is a new row';
    END IF;
    IF TG_TABLE_NAME = 'ip_asset_classes' THEN
        IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.scheme IS DISTINCT FROM OLD.scheme
           OR NEW.class_code IS DISTINCT FROM OLD.class_code OR NEW.description IS DISTINCT FROM OLD.description
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'ip_asset_classes: a class and its specification cannot be edited, only withdrawn';
        END IF;
        IF OLD.status = 'WITHDRAWN' THEN
            RAISE EXCEPTION 'ip_asset_classes: a withdrawn class is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'ip_asset_territories' THEN
        IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.territory IS DISTINCT FROM OLD.territory
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'ip_asset_territories: the territory of a row cannot be edited';
        END IF;
        IF OLD.status IN ('REFUSED','LAPSED') THEN
            RAISE EXCEPTION 'ip_asset_territories: a refused or lapsed territory is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'ip_encumbrances' THEN
        IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.kind IS DISTINCT FROM OLD.kind
           OR NEW.holder_name IS DISTINCT FROM OLD.holder_name OR NEW.description IS DISTINCT FROM OLD.description
           OR NEW.granted_on IS DISTINCT FROM OLD.granted_on OR NEW.contract_id IS DISTINCT FROM OLD.contract_id
           OR NEW.evidence_ref IS DISTINCT FROM OLD.evidence_ref OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'ip_encumbrances: the terms of an encumbrance cannot be edited, only released';
        END IF;
        IF OLD.status = 'RELEASED' THEN
            RAISE EXCEPTION 'ip_encumbrances: a released encumbrance is final';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['ip_ownership','ip_asset_classes','ip_asset_territories','ip_encumbrances'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%s_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%s_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION ip_model_guard()', t, t);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))',
            t || '_tenant_isolation', t);
    END LOOP;
END $$;

COMMIT;
