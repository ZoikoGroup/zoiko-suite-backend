-- Refused while a permit is PENDING or EXPIRED: the earlier constraints do not allow those statuses.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM permits WHERE status IN ('PENDING','EXPIRED')) THEN
        RAISE EXCEPTION '000008 down refused: pending or expired permits exist';
    END IF;
END $$;
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_submitted;
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_reason;
ALTER TABLE permits ADD CONSTRAINT ck_permit_reason CHECK (status IN ('APPLIED','ACTIVE') OR (COALESCE(status_reason,'') <> ''
    AND status_changed_on IS NOT NULL AND COALESCE(status_changed_by,'') <> ''));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_granted;
ALTER TABLE permits ADD CONSTRAINT ck_permit_granted CHECK (status IN ('APPLIED','WITHDRAWN') OR (COALESCE(permit_no,'') <> '' AND issued_on IS NOT NULL));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_status;
ALTER TABLE permits ADD CONSTRAINT ck_permit_status CHECK (status IN ('APPLIED','ACTIVE','SUSPENDED','REVOKED','SURRENDERED','WITHDRAWN'));
ALTER TABLE permits DROP COLUMN IF EXISTS submitted_on, DROP COLUMN IF EXISTS submission_ref;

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
