-- LEG-10 lifecycle: a PENDING state (the application has been submitted to the authority) and an EXPIRED state that is
-- recorded against the authority's evidence (spec section 12: SubmitApplication, RecordExpiry).
--
-- APPLIED is the application being prepared; PENDING is the application submitted, awaiting the authority, with the
-- authority's own reference. A permit can be granted or withdrawn from either.
--
-- Until now EXPIRED existed only as a reading of the dates. A stored EXPIRED is the authority's word and is final. The
-- date-derived reading remains, and is now labelled as date-only (expiry_basis), because authority evidence outranks a
-- calculated expiry (spec 12.1) and the platform must not present a calculation as the authority's decision.

ALTER TABLE permits ADD COLUMN IF NOT EXISTS submitted_on   DATE;
ALTER TABLE permits ADD COLUMN IF NOT EXISTS submission_ref TEXT;

ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_status;
ALTER TABLE permits ADD CONSTRAINT ck_permit_status CHECK (status IN ('APPLIED','PENDING','ACTIVE','SUSPENDED','REVOKED','SURRENDERED','WITHDRAWN','EXPIRED'));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_granted;
ALTER TABLE permits ADD CONSTRAINT ck_permit_granted CHECK (status IN ('APPLIED','PENDING','WITHDRAWN') OR (COALESCE(permit_no,'') <> '' AND issued_on IS NOT NULL));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_reason;
ALTER TABLE permits ADD CONSTRAINT ck_permit_reason CHECK (status IN ('APPLIED','PENDING','ACTIVE') OR (COALESCE(status_reason,'') <> ''
    AND status_changed_on IS NOT NULL AND COALESCE(status_changed_by,'') <> ''));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_submitted;
ALTER TABLE permits ADD CONSTRAINT ck_permit_submitted CHECK (status <> 'PENDING' OR (submitted_on IS NOT NULL AND COALESCE(submission_ref,'') <> ''));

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
