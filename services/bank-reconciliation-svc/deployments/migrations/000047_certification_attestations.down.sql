-- Migration: 000047_certification_attestations.down.sql
-- Drops the attestation record. The fingerprint and manifest digest it names remain on the manifest (000031, 000035).
BEGIN;
SET LOCAL lock_timeout = '10s';
DROP TABLE IF EXISTS reconciliation_certification_attestations;
DROP FUNCTION IF EXISTS guard_certification_attestation();
COMMIT;
