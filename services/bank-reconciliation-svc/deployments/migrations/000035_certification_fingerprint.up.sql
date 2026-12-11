-- Migration: 000035_certification_fingerprint.up.sql
-- BR-13 (remainder), CTO directive ZS-BNK05-CTO-001 D1.5: the protected-field fingerprint a certification was bound to
-- is stored on the append-only manifest, with the version of the algorithm and field set that produced it.
-- (ZS-SVC-E-001 §4 "Approval/finality/certification commands bind a protected-field fingerprint".)
--
-- Both columns are nullable: a manifest written before this migration has no fingerprint and is not rewritten (the
-- manifest table is append-only). New manifests always carry one; the check constrains its shape.
-- Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE reconciliation_certificate_manifests ADD COLUMN IF NOT EXISTS protected_fingerprint TEXT;
ALTER TABLE reconciliation_certificate_manifests ADD COLUMN IF NOT EXISTS fingerprint_version SMALLINT;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'manifest_fingerprint_shape') THEN
        ALTER TABLE reconciliation_certificate_manifests ADD CONSTRAINT manifest_fingerprint_shape CHECK (
            (protected_fingerprint IS NULL AND fingerprint_version IS NULL)
            OR (protected_fingerprint ~ '^[0-9a-f]{64}$' AND fingerprint_version >= 1));
    END IF;
END $$;

-- A schema-2 manifest states its fingerprint inside the hashed text; the column must be that same value, so the two
-- cannot disagree.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'manifest_fingerprint_matches_text') THEN
        ALTER TABLE reconciliation_certificate_manifests ADD CONSTRAINT manifest_fingerprint_matches_text CHECK (
            schema_version < 2
            OR (manifest_text::jsonb #>> '{protected_fingerprint,digest}') = protected_fingerprint);
    END IF;
END $$;

COMMIT;
