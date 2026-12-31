-- LEG-10 condition lifecycle: the authority can waive or remove a condition it attached (spec 12: PermitConditionChanged).
-- Until now a condition could only be added or met. A WAIVED condition is final, is never deleted, and is recorded
-- against the authority's evidence with a reason; the wording and date of a condition stay uneditable.
BEGIN;

ALTER TABLE permit_conditions ADD COLUMN IF NOT EXISTS waived_on          DATE;
ALTER TABLE permit_conditions ADD COLUMN IF NOT EXISTS waived_by          TEXT;
ALTER TABLE permit_conditions ADD COLUMN IF NOT EXISTS waive_reason       TEXT;
ALTER TABLE permit_conditions ADD COLUMN IF NOT EXISTS waive_evidence_ref TEXT;

ALTER TABLE permit_conditions DROP CONSTRAINT IF EXISTS ck_pc_status;
ALTER TABLE permit_conditions ADD CONSTRAINT ck_pc_status CHECK (status IN ('OPEN','MET','WAIVED'));
ALTER TABLE permit_conditions DROP CONSTRAINT IF EXISTS ck_pc_waived;
ALTER TABLE permit_conditions ADD CONSTRAINT ck_pc_waived CHECK (status <> 'WAIVED' OR (waived_on IS NOT NULL AND COALESCE(waived_by,'') <> ''
    AND COALESCE(waive_reason,'') <> '' AND COALESCE(waive_evidence_ref,'') <> ''));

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
        IF OLD.status IN ('REVOKED','SURRENDERED','WITHDRAWN','EXPIRED') THEN
            RAISE EXCEPTION 'permits: a revoked, surrendered, withdrawn or expired permit is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'permit_conditions' THEN
        IF NEW.permit_id IS DISTINCT FROM OLD.permit_id OR NEW.description IS DISTINCT FROM OLD.description
           OR NEW.due_date IS DISTINCT FROM OLD.due_date OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'permit_conditions: a condition''s wording and date cannot be edited';
        END IF;
        IF OLD.status IN ('MET','WAIVED') THEN
            RAISE EXCEPTION 'permit_conditions: a met or waived condition is final';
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

COMMIT;
