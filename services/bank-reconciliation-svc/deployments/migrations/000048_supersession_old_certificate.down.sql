-- Migration: 000048_supersession_old_certificate.down.sql
-- Drops the recorded old-certificate facts and restores the 000037 guard. The facts remain on each manifest and in the events.
BEGIN;
SET LOCAL lock_timeout = '10s';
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
        RETURN NEW;
    END IF;

    IF (NEW.request_id, NEW.tenant_id, NEW.legal_entity_id, NEW.run_id, NEW.original_certifier, NEW.requested_by,
        NEW.reason, NEW.created_at)
       IS DISTINCT FROM
       (OLD.request_id, OLD.tenant_id, OLD.legal_entity_id, OLD.run_id, OLD.original_certifier, OLD.requested_by,
        OLD.reason, OLD.created_at) THEN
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
ALTER TABLE run_supersession_requests
    DROP COLUMN IF EXISTS old_certificate_id, DROP COLUMN IF EXISTS old_fingerprint, DROP COLUMN IF EXISTS old_manifest_sha256,
    DROP COLUMN IF EXISTS expected_fingerprint_verified, DROP COLUMN IF EXISTS evidence_id;
COMMIT;
