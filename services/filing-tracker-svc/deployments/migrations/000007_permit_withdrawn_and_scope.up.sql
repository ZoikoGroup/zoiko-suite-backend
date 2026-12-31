-- LEG-10: a withdrawn state for applications, and structured permit scope.
--
-- WITHDRAWN: an application the entity withdrew before the authority decided it. It is final and is reached only
-- from APPLIED. A granted permit that is given up is SURRENDERED, not withdrawn.
--
-- Scope: the free-text permits.scope stays as given. Structured scope items say, one fact at a time, which site,
-- activity, product or area the permit covers. An item is never edited; when the permit stops covering it the item
-- is ended with a reason, and the history stays.

ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_status;
ALTER TABLE permits ADD CONSTRAINT ck_permit_status CHECK (status IN ('APPLIED','ACTIVE','SUSPENDED','REVOKED','SURRENDERED','WITHDRAWN'));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_granted;
ALTER TABLE permits ADD CONSTRAINT ck_permit_granted CHECK (status IN ('APPLIED','WITHDRAWN') OR (COALESCE(permit_no,'') <> '' AND issued_on IS NOT NULL));
-- ck_permit_reason already requires a reason, date and actor for every status other than APPLIED and ACTIVE.

CREATE TABLE IF NOT EXISTS permit_scope_items (
    scope_id    TEXT        NOT NULL,
    tenant_id   TEXT        NOT NULL,
    permit_id   TEXT        NOT NULL,
    kind        TEXT        NOT NULL,
    value       TEXT        NOT NULL,
    detail      TEXT        NOT NULL DEFAULT '',
    added_by    TEXT        NOT NULL,
    added_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_on    DATE,
    ended_by    TEXT,
    end_reason  TEXT,
    PRIMARY KEY (scope_id, tenant_id),
    CONSTRAINT ck_pscope_kind CHECK (kind IN ('SITE','ACTIVITY','PRODUCT','AREA','OTHER')),
    CONSTRAINT ck_pscope_end CHECK ((ended_on IS NULL) = (COALESCE(ended_by,'') = '') AND (ended_on IS NULL OR COALESCE(end_reason,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_pscope_permit ON permit_scope_items (tenant_id, permit_id);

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
        IF OLD.status IN ('REVOKED','SURRENDERED','WITHDRAWN') THEN
            RAISE EXCEPTION 'permits: a revoked, surrendered or withdrawn permit is final';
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
    IF TG_TABLE_NAME = 'permit_scope_items' THEN
        IF NEW.permit_id IS DISTINCT FROM OLD.permit_id OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.value IS DISTINCT FROM OLD.value
           OR NEW.detail IS DISTINCT FROM OLD.detail OR NEW.added_by IS DISTINCT FROM OLD.added_by OR NEW.added_at IS DISTINCT FROM OLD.added_at THEN
            RAISE EXCEPTION 'permit_scope_items: a scope item cannot be edited; end it and add another';
        END IF;
        IF OLD.ended_on IS NOT NULL THEN
            RAISE EXCEPTION 'permit_scope_items: an ended scope item is final';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['permit_scope_items'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%I_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%I_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION permit_guard()', t, t);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t || '_tenant_isolation', t);
    END LOOP;
END $$;
