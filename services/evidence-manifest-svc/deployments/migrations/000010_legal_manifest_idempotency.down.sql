-- Drops the idempotency record of legal manifests; the manifests themselves stay.
-- A replay after this rollback seals a new manifest again.
CREATE OR REPLACE FUNCTION reject_manifest_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'evidence_manifests rows are never deleted (manifest %)', OLD.manifest_id;
    END IF;
    IF OLD.status <> 'PENDING' THEN
        RAISE EXCEPTION 'evidence manifest % is % and immutable', OLD.manifest_id, OLD.status;
    END IF;
    IF NEW.manifest_id IS DISTINCT FROM OLD.manifest_id
        OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
        OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
        OR NEW.scenario_type IS DISTINCT FROM OLD.scenario_type
        OR NEW.requested_by IS DISTINCT FROM OLD.requested_by
        OR NEW.requested_at IS DISTINCT FROM OLD.requested_at
        OR NEW.subject_type IS DISTINCT FROM OLD.subject_type
        OR NEW.subject_id IS DISTINCT FROM OLD.subject_id
        OR NEW.purpose IS DISTINCT FROM OLD.purpose
        OR NEW.access_expires_at IS DISTINCT FROM OLD.access_expires_at THEN
        RAISE EXCEPTION 'evidence manifest % identity and scope columns are immutable', OLD.manifest_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP INDEX IF EXISTS uq_evidence_manifests_legal_idempotency;
ALTER TABLE evidence_manifests DROP CONSTRAINT IF EXISTS evidence_manifests_idempotency_check;
ALTER TABLE evidence_manifests DROP COLUMN IF EXISTS request_hash, DROP COLUMN IF EXISTS idempotency_key;
