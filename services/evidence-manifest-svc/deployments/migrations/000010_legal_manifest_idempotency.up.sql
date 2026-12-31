-- Idempotent replay of POST /v1/legal-evidence-manifests.
--
-- A legal service that retries a seal (timeout, redelivery) used to seal a second
-- manifest. With an Idempotency-Key the request is now recorded on the manifest
-- row together with a SHA-256 fingerprint of the request: an identical replay
-- returns the stored manifest (no new manifest, no new outbox event); the same
-- key with a different request is refused (409). Same pattern as
-- obligations-svc licence_evaluations (tenant, idempotency key, request hash).
--
-- Both columns are NULL for every manifest sealed without a key, and for every
-- non-legal kind; they are set together or not at all. No new table, so the RLS
-- policies of 000003 and the immutability triggers still cover the row; the
-- trigger now freezes the two columns as well.

ALTER TABLE evidence_manifests
    ADD COLUMN idempotency_key TEXT,
    ADD COLUMN request_hash    TEXT;

ALTER TABLE evidence_manifests
    ADD CONSTRAINT evidence_manifests_idempotency_check CHECK (
        (idempotency_key IS NULL AND request_hash IS NULL)
        OR (scenario_type = 'LEGAL_EVIDENCE' AND btrim(idempotency_key) <> '' AND request_hash IS NOT NULL));

CREATE UNIQUE INDEX uq_evidence_manifests_legal_idempotency
    ON evidence_manifests (tenant_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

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
        OR NEW.access_expires_at IS DISTINCT FROM OLD.access_expires_at
        OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key
        OR NEW.request_hash IS DISTINCT FROM OLD.request_hash THEN
        RAISE EXCEPTION 'evidence manifest % identity and scope columns are immutable', OLD.manifest_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
