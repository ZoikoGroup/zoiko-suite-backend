-- Migration: 000048_supersession_old_certificate.up.sql
-- CTO directive ZS-BNK05-CTO-001 D3.1: a supersession request records its reason, EVIDENCE and the EXPECTED OLD CERTIFICATE
-- FINGERPRINT. The service reads the run's certificate and manifest itself (never trusting a caller) and records the certificate id,
-- the manifest's fingerprint and digest, whether the requester's expected fingerprint (what they reviewed) matched, and an evidence
-- reference. The facts are immutable once recorded and the database checks they are the run's own certificate and manifest.
-- Requests made before this migration carry NULLs (not backfilled: append-only evidence is not invented afterwards). Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE run_supersession_requests
    ADD COLUMN IF NOT EXISTS old_certificate_id UUID REFERENCES reconciliation_certificates (certificate_id),
    ADD COLUMN IF NOT EXISTS old_fingerprint CHAR(64),
    ADD COLUMN IF NOT EXISTS old_manifest_sha256 CHAR(64),
    ADD COLUMN IF NOT EXISTS expected_fingerprint_verified BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS evidence_id VARCHAR(255);

CREATE OR REPLACE FUNCTION guard_run_supersession_request() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    subject RECORD;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'run_supersession_requests are append-only evidence: DELETE is not permitted';
    END IF;

    IF TG_OP = 'INSERT' THEN
        SELECT status, tenant_id, certified_by_principal_id INTO subject FROM reconciliation_runs WHERE run_id = NEW.run_id;
        IF subject.status IS DISTINCT FROM 'CERTIFIED' OR subject.tenant_id IS DISTINCT FROM NEW.tenant_id THEN
            RAISE EXCEPTION 'only a CERTIFIED run can be superseded through a governed request' USING ERRCODE = '23514';
        END IF;
        IF NEW.status <> 'REQUESTED' THEN
            RAISE EXCEPTION 'a supersession request starts as REQUESTED' USING ERRCODE = '23514';
        END IF;
        IF NEW.original_certifier IS DISTINCT FROM subject.certified_by_principal_id THEN
            RAISE EXCEPTION 'original_certifier must be the run''s recorded certifier' USING ERRCODE = '23514';
        END IF;
        -- D3.1: the old certificate it records is this run's own, and its fingerprint is the manifest's own (never a caller's claim).
        IF NEW.old_certificate_id IS DISTINCT FROM (SELECT certificate_id FROM reconciliation_certificates WHERE run_id = NEW.run_id AND tenant_id = NEW.tenant_id) THEN
            RAISE EXCEPTION 'old_certificate_id must be the certificate of the run being superseded' USING ERRCODE = '23514';
        END IF;
        IF NEW.old_fingerprint IS DISTINCT FROM (SELECT protected_fingerprint FROM reconciliation_certificate_manifests WHERE certificate_id = NEW.old_certificate_id)
           OR NEW.old_manifest_sha256 IS DISTINCT FROM (SELECT manifest_sha256 FROM reconciliation_certificate_manifests WHERE certificate_id = NEW.old_certificate_id) THEN
            RAISE EXCEPTION 'the recorded old fingerprint and manifest digest must be the stored manifest''s own' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF (NEW.request_id, NEW.tenant_id, NEW.legal_entity_id, NEW.run_id, NEW.original_certifier, NEW.requested_by,
        NEW.reason, NEW.created_at, NEW.old_certificate_id, NEW.old_fingerprint, NEW.old_manifest_sha256,
        NEW.expected_fingerprint_verified, NEW.evidence_id)
       IS DISTINCT FROM
       (OLD.request_id, OLD.tenant_id, OLD.legal_entity_id, OLD.run_id, OLD.original_certifier, OLD.requested_by,
        OLD.reason, OLD.created_at, OLD.old_certificate_id, OLD.old_fingerprint, OLD.old_manifest_sha256,
        OLD.expected_fingerprint_verified, OLD.evidence_id) THEN
        RAISE EXCEPTION 'run_supersession_requests: the request facts are immutable' USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('REJECTED','CANCELLED','EXECUTED') THEN
        RAISE EXCEPTION 'run_supersession_requests: a % request is final', OLD.status USING ERRCODE = '23514';
    END IF;
    IF NOT ((OLD.status = 'REQUESTED' AND NEW.status IN ('APPROVED','REJECTED','CANCELLED'))
         OR (OLD.status = 'APPROVED'  AND NEW.status IN ('EXECUTED','CANCELLED'))) THEN
        RAISE EXCEPTION 'run_supersession_requests: % -> % is not allowed', OLD.status, NEW.status USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'APPROVED' AND (NEW.decided_by, NEW.decided_at, NEW.approval_expires_at)
       IS DISTINCT FROM (OLD.decided_by, OLD.decided_at, OLD.approval_expires_at) THEN
        RAISE EXCEPTION 'run_supersession_requests: the approval is immutable' USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'EXECUTED' AND NEW.approval_expires_at < now() THEN
        RAISE EXCEPTION 'run_supersession_requests: the approval has expired' USING ERRCODE = '23514';
    END IF;
    IF NEW.version <> OLD.version + 1 THEN
        RAISE EXCEPTION 'run_supersession_requests: version must advance by one' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

COMMIT;
