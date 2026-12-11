-- Migration: 000035_certification_fingerprint.down.sql
-- Rolls back the fingerprint columns. The manifest text itself (schema 2) still carries the fingerprint inside its
-- hashed content, so no evidence is lost by dropping the convenience columns.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE reconciliation_certificate_manifests DROP CONSTRAINT IF EXISTS manifest_fingerprint_matches_text;
ALTER TABLE reconciliation_certificate_manifests DROP CONSTRAINT IF EXISTS manifest_fingerprint_shape;
ALTER TABLE reconciliation_certificate_manifests DROP COLUMN IF EXISTS fingerprint_version;
ALTER TABLE reconciliation_certificate_manifests DROP COLUMN IF EXISTS protected_fingerprint;

COMMIT;
