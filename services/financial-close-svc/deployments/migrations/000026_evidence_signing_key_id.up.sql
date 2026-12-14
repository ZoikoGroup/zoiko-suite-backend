-- Migration 000026: record which key signed each piece of evidence.
--
-- Close evidence (the certified trial-balance hash and the reliance manifest) and ACC-16 financial snapshots were
-- signed with one HMAC key (CLOSE_SIGNING_KEY) and no record of which key: rotating it would have made every earlier
-- signature unverifiable. Evidence is now signed by a key ring (internal/signing: ECDSA P-256 under a PEM or Cloud
-- KMS key, rotation by key id), and the signing key id is stored with the signature.
--
-- NULL is evidence signed before this migration, by the legacy HMAC key; it verifies under the key id configured as
-- CLOSE_SIGNING_KEY_ID (default "legacy"). Adding nullable columns is catalog-only.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE close_evidences
    ADD COLUMN signing_key_id VARCHAR(100);

ALTER TABLE financial_snapshots
    ADD COLUMN signing_key_id VARCHAR(100);

COMMIT;
