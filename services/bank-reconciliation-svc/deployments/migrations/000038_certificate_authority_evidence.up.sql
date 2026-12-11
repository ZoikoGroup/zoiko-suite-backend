-- Migration: 000038_certificate_authority_evidence.up.sql
-- BR-17j, CTO directive ZS-BNK05-CTO-001 D1 (owner sign-off pending). The authority and independence a certificate
-- was issued under, as an append-only fact in the certificate's own transaction: the certifier, the run version,
-- the PDP decision (id, basis, policy set version, obligations, reason codes, expiry) and the segregation-of-duties
-- outcome with the preparer set it was tested against (ZS-IAM-001 §8.2/§20; Reconciliation Control Framework,
-- ControlCertification). Certificates issued before this migration have no row; that is stated, never back-filled.
-- Re-runnable; no existing row is validated.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS certificate_authority_evidence (
    certificate_id    UUID PRIMARY KEY REFERENCES reconciliation_certificates (certificate_id),
    tenant_id         UUID NOT NULL,
    run_id            UUID NOT NULL REFERENCES reconciliation_runs (run_id),
    certifier         VARCHAR(255) NOT NULL,
    run_version       BIGINT NOT NULL,
    decision_captured BOOLEAN NOT NULL,
    decision_id       VARCHAR(255),
    decision_basis    VARCHAR(255),
    policy_set_version VARCHAR(255),
    obligations       JSONB NOT NULL DEFAULT '[]'::jsonb,
    reason_codes      JSONB NOT NULL DEFAULT '[]'::jsonb,
    decision_expires_at TIMESTAMPTZ,
    decided_at        TIMESTAMPTZ,
    sod_result        VARCHAR(16) NOT NULL,
    preparers_checked JSONB NOT NULL DEFAULT '[]'::jsonb,
    certified_at      TIMESTAMPTZ NOT NULL,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT certificate_authority_sod CHECK (sod_result = 'PASSED'),
    CONSTRAINT certificate_authority_decision CHECK (
        NOT decision_captured OR (decision_id IS NOT NULL AND decision_id <> '' AND decided_at IS NOT NULL)),
    CONSTRAINT certificate_authority_independent CHECK (NOT (preparers_checked ? certifier))
);

CREATE INDEX IF NOT EXISTS idx_certificate_authority_run ON certificate_authority_evidence (tenant_id, run_id);

ALTER TABLE certificate_authority_evidence ENABLE ROW LEVEL SECURITY;
ALTER TABLE certificate_authority_evidence FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON certificate_authority_evidence;
CREATE POLICY tenant_isolation_policy ON certificate_authority_evidence FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

CREATE OR REPLACE FUNCTION guard_certificate_authority_evidence() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'certificate_authority_evidence is append-only evidence' USING ERRCODE = '23514';
END $$;

DROP TRIGGER IF EXISTS trg_guard_certificate_authority_evidence_ud ON certificate_authority_evidence;
CREATE TRIGGER trg_guard_certificate_authority_evidence_ud
    BEFORE UPDATE OR DELETE ON certificate_authority_evidence
    FOR EACH ROW EXECUTE FUNCTION guard_certificate_authority_evidence();

COMMIT;
