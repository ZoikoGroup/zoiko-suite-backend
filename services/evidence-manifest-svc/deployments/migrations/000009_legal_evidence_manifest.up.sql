-- LegalEvidenceManifest (Legal spec: "source digests, approvals, signatures,
-- external acknowledgements and target-domain references"; LEG-CTRL-034,
-- LEG-CTRL-039, negative paths T49/T50).
--
-- A legal manifest is a new KIND of the existing evidence manifest, not a new
-- table: scenario_type LEGAL_EVIDENCE, records pushed by a legal service, sealed
-- with the same checksum_sha256 and the same PENDING -> GENERATED lifecycle.
-- No new table, so the RLS policies of migration 000003 already cover it.
--
-- The four new columns exist so readiness can be looked up by subject without
-- scanning records. The same facts are ALSO sealed (they are in the LEGAL_HEADER
-- record), and the immutability trigger now freezes the columns as well.

ALTER TABLE evidence_manifests DROP CONSTRAINT IF EXISTS evidence_manifests_scenario_type_check;
ALTER TABLE evidence_manifests
    ADD CONSTRAINT evidence_manifests_scenario_type_check
    CHECK (scenario_type IN ('AUDIT', 'REGULATOR', 'LEGAL_DISCOVERY', 'COMPLIANCE_REVIEW', 'LEGAL_EVIDENCE'));

ALTER TABLE manifest_records DROP CONSTRAINT IF EXISTS manifest_records_source_type_check;
ALTER TABLE manifest_records
    ADD CONSTRAINT manifest_records_source_type_check
    CHECK (source_type IN ('GOVERNANCE_DECISION', 'ACCESS_DECISION', 'WORKFLOW_INSTANCE', 'WORKFLOW_HISTORY',
        'LEGAL_HEADER', 'LEGAL_SOURCE_DIGEST', 'LEGAL_APPROVAL', 'LEGAL_SIGNATURE', 'LEGAL_EXTERNAL_ACK', 'LEGAL_TARGET_REF'));

ALTER TABLE evidence_manifests
    ADD COLUMN subject_type       VARCHAR(40),
    ADD COLUMN subject_id         VARCHAR(255),
    ADD COLUMN purpose            VARCHAR(10) CHECK (purpose IN ('ACTION', 'EXPORT')),
    ADD COLUMN access_expires_at  TIMESTAMPTZ;

-- A LEGAL_EVIDENCE manifest names its subject and purpose; an EXPORT package
-- also carries an access expiry (T50). Other kinds carry none of the four.
ALTER TABLE evidence_manifests
    ADD CONSTRAINT evidence_manifests_legal_shape_check CHECK (
        (scenario_type = 'LEGAL_EVIDENCE'
            AND subject_type IS NOT NULL AND subject_id IS NOT NULL AND purpose IS NOT NULL
            AND (purpose <> 'EXPORT' OR access_expires_at IS NOT NULL))
        OR
        (scenario_type <> 'LEGAL_EVIDENCE'
            AND subject_type IS NULL AND subject_id IS NULL AND purpose IS NULL AND access_expires_at IS NULL)
    );

CREATE INDEX idx_evidence_manifests_legal_subject
    ON evidence_manifests (tenant_id, legal_entity_id, subject_type, subject_id, purpose, generated_at DESC)
    WHERE scenario_type = 'LEGAL_EVIDENCE';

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
