-- Refused (a constraint or DROP fails) while any Q1 data exists: rejected permits, change requests, facts, conflicts,
-- renewal history and link lineage are records of fact and are not discarded.
BEGIN;

DO $$
DECLARE n BIGINT;
BEGIN
    SELECT (SELECT count(*) FROM permit_change_requests) + (SELECT count(*) FROM permit_authority_facts)
         + (SELECT count(*) FROM permit_conflicts) + (SELECT count(*) FROM permit_renewals)
         + (SELECT count(*) FROM permit_filing_links) + (SELECT count(*) FROM permit_evidence_verifications)
         + (SELECT count(*) FROM permits WHERE status = 'REJECTED') INTO n;
    IF n > 0 THEN
        RAISE EXCEPTION '000015 down refused: % Q1 records exist (change requests, facts, conflicts, renewals, links, verifications or rejected permits)', n;
    END IF;
END $$;

DROP TABLE IF EXISTS permit_filing_links;
DROP TABLE IF EXISTS permit_renewals;
DROP TABLE IF EXISTS permit_conflicts;
DROP FUNCTION IF EXISTS permit_conflict_guard();
DROP TABLE IF EXISTS permit_authority_facts;
DROP TABLE IF EXISTS permit_change_requests;
DROP FUNCTION IF EXISTS permit_change_request_guard();
DROP TABLE IF EXISTS permit_evidence_verifications;
DROP FUNCTION IF EXISTS permit_verification_guard();

ALTER TABLE permit_evidence DROP CONSTRAINT IF EXISTS ck_pe_role;
ALTER TABLE permit_evidence DROP CONSTRAINT IF EXISTS ck_pe_digest;
ALTER TABLE permit_evidence DROP COLUMN IF EXISTS evidence_role;
ALTER TABLE permit_evidence DROP COLUMN IF EXISTS evidence_digest;

ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_granted;
ALTER TABLE permits ADD CONSTRAINT ck_permit_granted CHECK (status IN ('APPLIED','PENDING','WITHDRAWN') OR (COALESCE(permit_no,'') <> '' AND issued_on IS NOT NULL));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_status;
ALTER TABLE permits ADD CONSTRAINT ck_permit_status CHECK (status IN ('APPLIED','PENDING','ACTIVE','SUSPENDED','REVOKED','SURRENDERED','WITHDRAWN','EXPIRED'));
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_precision;
ALTER TABLE permits DROP CONSTRAINT IF EXISTS ck_permit_conflict;
ALTER TABLE permits DROP COLUMN IF EXISTS expiry_precision;
ALTER TABLE permits DROP COLUMN IF EXISTS valid_from_precision;
ALTER TABLE permits DROP COLUMN IF EXISTS issued_precision;
ALTER TABLE permits DROP COLUMN IF EXISTS conflict_status;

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
