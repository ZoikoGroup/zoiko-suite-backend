-- Fails if any LEGAL_EVIDENCE manifest or legal record exists: evidence is never
-- deleted to make a rollback pass. Remove the rows deliberately first.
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
        OR NEW.requested_at IS DISTINCT FROM OLD.requested_at THEN
        RAISE EXCEPTION 'evidence manifest % identity and scope columns are immutable', OLD.manifest_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP INDEX IF EXISTS idx_evidence_manifests_legal_subject;
ALTER TABLE evidence_manifests DROP CONSTRAINT IF EXISTS evidence_manifests_legal_shape_check;
ALTER TABLE evidence_manifests
    DROP COLUMN access_expires_at, DROP COLUMN purpose, DROP COLUMN subject_id, DROP COLUMN subject_type;

ALTER TABLE manifest_records DROP CONSTRAINT IF EXISTS manifest_records_source_type_check;
ALTER TABLE manifest_records
    ADD CONSTRAINT manifest_records_source_type_check
    CHECK (source_type IN ('GOVERNANCE_DECISION', 'ACCESS_DECISION', 'WORKFLOW_INSTANCE', 'WORKFLOW_HISTORY'));

ALTER TABLE evidence_manifests DROP CONSTRAINT IF EXISTS evidence_manifests_scenario_type_check;
ALTER TABLE evidence_manifests
    ADD CONSTRAINT evidence_manifests_scenario_type_check
    CHECK (scenario_type IN ('AUDIT', 'REGULATOR', 'LEGAL_DISCOVERY', 'COMPLIANCE_REVIEW'));
