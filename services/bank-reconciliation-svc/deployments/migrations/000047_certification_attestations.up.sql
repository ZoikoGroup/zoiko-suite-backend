-- Migration: 000047_certification_attestations.up.sql
-- CTO directive ZS-BNK05-CTO-001 D1.6: "Record attestation actor/time and review evidence". An append-only record, written in the
-- certification transaction under the same exclusive account locks, of WHAT BASIS a certifier certified on:
--   FINGERPRINT_VERIFIED  the certifier sent the protected fingerprint of the preview they reviewed, and the service's recomputation
--                         under the locks matched it (a mismatch refuses the certification, so it is never recorded)
--   NO_FINGERPRINT        the certification carried no fingerprint (allowed while BANKREC_REQUIRE_CERT_FINGERPRINT is off): the
--                         certifier is on record as having certified WITHOUT being bound to a reviewed snapshot.
-- A fingerprint is a hash, not a digital signature or proof of human review by itself (directive D1.5); this records what was
-- bound, by whom and when, and the exact manifest it matched. Certificates issued before this migration have no attestation row and
-- are not backfilled (append-only evidence is never invented after the fact). Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS reconciliation_certification_attestations (
    certificate_id       UUID PRIMARY KEY REFERENCES reconciliation_certificates (certificate_id),
    tenant_id            UUID NOT NULL,
    run_id               UUID NOT NULL REFERENCES reconciliation_runs (run_id),
    attested_by          VARCHAR(255) NOT NULL,
    attested_at          TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    review_basis         VARCHAR(24) NOT NULL,
    fingerprint_version  SMALLINT NOT NULL,
    fingerprint          CHAR(64) NOT NULL,
    run_version          BIGINT NOT NULL,
    manifest_sha256      CHAR(64) NOT NULL,
    CONSTRAINT attestation_basis CHECK (review_basis IN ('FINGERPRINT_VERIFIED', 'NO_FINGERPRINT')),
    CONSTRAINT attestation_fingerprint_format CHECK (fingerprint ~ '^[0-9a-f]{64}$' AND manifest_sha256 ~ '^[0-9a-f]{64}$')
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_certification_attestation_run ON reconciliation_certification_attestations (run_id);

ALTER TABLE reconciliation_certification_attestations ENABLE ROW LEVEL SECURITY;
ALTER TABLE reconciliation_certification_attestations FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON reconciliation_certification_attestations;
CREATE POLICY tenant_isolation_policy ON reconciliation_certification_attestations FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

CREATE OR REPLACE FUNCTION guard_certification_attestation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    c RECORD;
    m RECORD;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'reconciliation_certification_attestations rows are append-only evidence and can never be updated or deleted';
    END IF;
    SELECT tenant_id, run_id, bank_account_id, statement_date, certified_by_principal_id INTO c
    FROM reconciliation_certificates WHERE certificate_id = NEW.certificate_id;
    IF NOT FOUND OR c.run_id IS DISTINCT FROM NEW.run_id OR c.tenant_id <> NEW.tenant_id THEN
        PERFORM bankrec_insert_guard_failed('a certification attestation', 'must describe the certificate it is stored with (same tenant and run)');
    END IF;
    -- The attestor is the certifier of record, not whoever the caller names.
    IF c.certified_by_principal_id <> NEW.attested_by THEN
        PERFORM bankrec_insert_guard_failed('a certification attestation', 'must be attested by the certifier of the certificate');
    END IF;
    -- It binds the manifest the certificate was issued on, and the manifest must carry the same fingerprint.
    SELECT manifest_sha256, protected_fingerprint, fingerprint_version INTO m FROM reconciliation_certificate_manifests WHERE certificate_id = NEW.certificate_id;
    IF NOT FOUND OR m.manifest_sha256 <> NEW.manifest_sha256 OR m.protected_fingerprint IS DISTINCT FROM NEW.fingerprint
       OR m.fingerprint_version IS DISTINCT FROM NEW.fingerprint_version THEN
        PERFORM bankrec_insert_guard_failed('a certification attestation', 'must match the manifest and fingerprint the certificate was issued on');
    END IF;
    IF NOT bankrec_holds_account_day_exclusive(NEW.tenant_id, c.bank_account_id, c.statement_date) THEN
        PERFORM bankrec_insert_guard_failed('a certification attestation', 'can only be written while holding the exclusive account and account-day locks');
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_certification_attestation ON reconciliation_certification_attestations;
CREATE TRIGGER trg_guard_certification_attestation BEFORE INSERT OR UPDATE OR DELETE ON reconciliation_certification_attestations
    FOR EACH ROW EXECUTE FUNCTION guard_certification_attestation();

COMMIT;
