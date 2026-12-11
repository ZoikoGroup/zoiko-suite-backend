-- Migration: 000031_certificate_manifests.up.sql
-- BR-17e: a certificate carries the evidence it was certified on, and a certification's inputs have a total order.
--
-- The gap. A certificate stores counts and balances only. What it RELIED on (the carried-forward items it counted,
-- the matches it saw, the books it checked) lives in tables that keep changing: an item is cleared by a later run,
-- a group is reversed, a run is superseded. A year later nobody can show from the database what the certificate
-- was based on, and timestamps written by different application servers cannot order a decision against a
-- certification.
--
-- 1. THE MANIFEST. reconciliation_certificate_manifests: one append-only row per run-based certificate, written
--    by CertifyRun in the same transaction, under the exclusive account locks (BR-17c/d). It holds the evidence
--    as canonical JSON (RFC 8785: sorted keys, no insignificant whitespace, money as decimal strings, no floats,
--    no live joins) in manifest_text, its schema version, and its SHA-256. The database re-verifies the hash
--    (a CHECK over the stored text), so a manifest that does not hash to its own digest cannot be stored.
--    A certificate for a run must have its manifest by COMMIT (a deferred constraint trigger): this completes
--    BR-17d's "a certificate insert requires its manifest".
-- 2. THE EVIDENCE SEQUENCE. bankrec_evidence_seq stamps the moments that matter, in one total order that no
--    application clock can give: decided_seq (a group confirmed or rejected; an item approved or rejected),
--    reversed_seq (a group reversed), cleared_seq (an item cleared) and, on a certificate, evidence_cutoff_seq
--    (taken under the exclusive locks, so every decision with a smaller number had committed, and every later
--    writer is refused or waits). Stamped by triggers, so no caller can supply or forge one. Rows written before
--    this migration have NULL: they predate every cutoff.
-- 3. THE DATABASE CLOCK. The same triggers overwrite decided_at, reversed_at, cleared_at and (for a run-based
--    certificate) certified_at with clock_timestamp(): one clock, not now() (the transaction's start) and not the
--    application server's.
--
-- Not done here: the legacy certificate (run_id NULL) is exempt from the manifest and the cutoff, as from every
-- run-based check; BR-06 retires that path. Existing certificates get no manifest (none can be reconstructed).
--
-- Re-runnable (IF NOT EXISTS, CREATE OR REPLACE, triggers dropped first). The new CHECK on certificates is NOT
-- VALID: it binds new rows only.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE SEQUENCE IF NOT EXISTS bankrec_evidence_seq AS bigint START WITH 1 INCREMENT BY 1 CACHE 1;

-- The triggers below call nextval() as the INVOKING role, so the service's runtime role needs USAGE. Default
-- privileges (deployments/scripts/create-app-roles.sh) grant it on sequences the owner creates later; this makes it
-- explicit for the role the service runs as, when that role exists, so a migration run by a different role can't
-- leave every decision failing with "permission denied for sequence".
DO $do$ BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'app_bank_reconciliation') THEN
        GRANT USAGE, SELECT ON SEQUENCE bankrec_evidence_seq TO app_bank_reconciliation;
    END IF;
END $do$;

ALTER TABLE bank_match_groups ADD COLUMN IF NOT EXISTS decided_seq BIGINT;
ALTER TABLE bank_match_groups ADD COLUMN IF NOT EXISTS reversed_seq BIGINT;
ALTER TABLE reconciling_items ADD COLUMN IF NOT EXISTS decided_seq BIGINT;
ALTER TABLE reconciling_items ADD COLUMN IF NOT EXISTS cleared_seq BIGINT;
ALTER TABLE reconciliation_certificates ADD COLUMN IF NOT EXISTS evidence_cutoff_seq BIGINT;

-- ── stamping: match groups ──────────────────────────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION bankrec_stamp_group_evidence() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        -- Born PROPOSED (nothing to stamp) or, for a match the rules confirmed themselves, CONFIRMED.
        NEW.decided_seq := NULL;
        NEW.reversed_seq := NULL;
        IF NEW.status IN ('CONFIRMED', 'REJECTED') THEN
            NEW.decided_seq := nextval('bankrec_evidence_seq');
            NEW.decided_at := clock_timestamp();
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status = 'PROPOSED' AND NEW.status IN ('CONFIRMED', 'REJECTED') THEN
        NEW.decided_seq := nextval('bankrec_evidence_seq');
        NEW.decided_at := clock_timestamp();
        NEW.reversed_seq := OLD.reversed_seq;
    ELSIF OLD.status = 'CONFIRMED' AND NEW.status = 'REVERSED' THEN
        NEW.reversed_seq := nextval('bankrec_evidence_seq');
        NEW.reversed_at := clock_timestamp();
        NEW.decided_seq := OLD.decided_seq;
    ELSE
        -- Not a decision: the stamps can't be moved by hand.
        NEW.decided_seq := OLD.decided_seq;
        NEW.reversed_seq := OLD.reversed_seq;
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_stamp_group_evidence ON bank_match_groups;
CREATE TRIGGER trg_stamp_group_evidence BEFORE INSERT OR UPDATE ON bank_match_groups
    FOR EACH ROW EXECUTE FUNCTION bankrec_stamp_group_evidence();

-- ── stamping: reconciling items ─────────────────────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION bankrec_stamp_item_evidence() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        NEW.decided_seq := NULL;
        NEW.cleared_seq := NULL;
        RETURN NEW;
    END IF;
    IF OLD.status = 'PENDING_APPROVAL' AND NEW.status IN ('APPROVED', 'REJECTED') THEN
        NEW.decided_seq := nextval('bankrec_evidence_seq');
        NEW.decided_at := clock_timestamp();
        NEW.cleared_seq := OLD.cleared_seq;
    ELSIF OLD.status = 'APPROVED' AND NEW.status = 'CLEARED' THEN
        NEW.cleared_seq := nextval('bankrec_evidence_seq');
        NEW.cleared_at := clock_timestamp();
        NEW.decided_seq := OLD.decided_seq;
    ELSE
        NEW.decided_seq := OLD.decided_seq;
        NEW.cleared_seq := OLD.cleared_seq;
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_stamp_item_evidence ON reconciling_items;
CREATE TRIGGER trg_stamp_item_evidence BEFORE INSERT OR UPDATE ON reconciling_items
    FOR EACH ROW EXECUTE FUNCTION bankrec_stamp_item_evidence();

-- ── stamping: certificates ──────────────────────────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION bankrec_stamp_certificate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.run_id IS NULL THEN
        NEW.evidence_cutoff_seq := NULL; -- a legacy certificate has no cutoff
        RETURN NEW;
    END IF;
    NEW.certified_at := clock_timestamp();
    NEW.evidence_cutoff_seq := nextval('bankrec_evidence_seq');
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_stamp_certificate ON reconciliation_certificates;
CREATE TRIGGER trg_stamp_certificate BEFORE INSERT ON reconciliation_certificates
    FOR EACH ROW EXECUTE FUNCTION bankrec_stamp_certificate();

ALTER TABLE reconciliation_certificates DROP CONSTRAINT IF EXISTS certificates_cutoff_required;
ALTER TABLE reconciliation_certificates ADD CONSTRAINT certificates_cutoff_required
    CHECK (run_id IS NULL OR evidence_cutoff_seq IS NOT NULL) NOT VALID;

-- ── the manifest ────────────────────────────────────────────────────────────────────────────────────
-- Re-applying after a rollback: the down migration keeps the manifests (renamed ..._retained, append-only);
-- bring them back instead of creating an empty table beside them.
DO $do$
BEGIN
    IF to_regclass('reconciliation_certificate_manifests') IS NULL
       AND to_regclass('reconciliation_certificate_manifests_retained') IS NOT NULL THEN
        DROP TRIGGER IF EXISTS trg_retained_manifests_immutable ON reconciliation_certificate_manifests_retained;
        ALTER TABLE reconciliation_certificate_manifests_retained RENAME TO reconciliation_certificate_manifests;
    END IF;
END $do$;
DROP FUNCTION IF EXISTS bankrec_reject_retained_change();

CREATE TABLE IF NOT EXISTS reconciliation_certificate_manifests (
    certificate_id   UUID PRIMARY KEY REFERENCES reconciliation_certificates (certificate_id),
    tenant_id        UUID NOT NULL,
    run_id           UUID NOT NULL REFERENCES reconciliation_runs (run_id),
    bank_account_id  UUID NOT NULL,
    statement_date   DATE NOT NULL,
    schema_version   INT NOT NULL,
    manifest_text    TEXT NOT NULL,
    manifest_sha256  CHAR(64) NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT manifest_schema_version CHECK (schema_version >= 1),
    CONSTRAINT manifest_sha256_format CHECK (manifest_sha256 ~ '^[0-9a-f]{64}$'),
    -- The database re-verifies the digest over the exact stored text.
    CONSTRAINT manifest_sha256_matches CHECK (encode(sha256(convert_to(manifest_text, 'UTF8')), 'hex') = manifest_sha256),
    CONSTRAINT manifest_is_an_object CHECK (jsonb_typeof(manifest_text::jsonb) = 'object'
        AND (manifest_text::jsonb ->> 'schema_version') = schema_version::text)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_certificate_manifests_run ON reconciliation_certificate_manifests (run_id);

ALTER TABLE reconciliation_certificate_manifests ENABLE ROW LEVEL SECURITY;
ALTER TABLE reconciliation_certificate_manifests FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON reconciliation_certificate_manifests;
CREATE POLICY tenant_isolation_policy ON reconciliation_certificate_manifests FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

CREATE OR REPLACE FUNCTION guard_certificate_manifest() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    c RECORD;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'reconciliation_certificate_manifests rows are append-only evidence and can never be updated or deleted';
    END IF;
    SELECT tenant_id, run_id, bank_account_id, statement_date INTO c
    FROM reconciliation_certificates WHERE certificate_id = NEW.certificate_id;
    IF NOT FOUND OR c.run_id IS DISTINCT FROM NEW.run_id OR c.tenant_id <> NEW.tenant_id
       OR c.bank_account_id <> NEW.bank_account_id OR c.statement_date <> NEW.statement_date THEN
        PERFORM bankrec_insert_guard_failed('a certificate manifest', 'must describe the certificate it is stored with (same tenant, run, account and date)');
    END IF;
    IF NOT bankrec_holds_account_day_exclusive(NEW.tenant_id, NEW.bank_account_id, NEW.statement_date) THEN
        PERFORM bankrec_insert_guard_failed('a certificate manifest', 'can only be written while holding the exclusive account and account-day locks');
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_certificate_manifest ON reconciliation_certificate_manifests;
CREATE TRIGGER trg_guard_certificate_manifest BEFORE INSERT OR UPDATE OR DELETE ON reconciliation_certificate_manifests
    FOR EACH ROW EXECUTE FUNCTION guard_certificate_manifest();

-- A run-based certificate must have its manifest by COMMIT (BR-17d, completed here).
CREATE OR REPLACE FUNCTION guard_certificate_has_manifest() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.run_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM reconciliation_certificate_manifests m WHERE m.certificate_id = NEW.certificate_id) THEN
        RAISE EXCEPTION 'certificate_manifest_required: a certificate for a run must be stored with its manifest'
            USING ERRCODE = '23514', CONSTRAINT = 'evidence_insert_guard';
    END IF;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_certificate_requires_manifest ON reconciliation_certificates;
CREATE CONSTRAINT TRIGGER trg_certificate_requires_manifest AFTER INSERT ON reconciliation_certificates
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION guard_certificate_has_manifest();

COMMIT;
