-- Migration 000026 down: drops the signing key ids. Refused while any evidence was signed by a key other than the
-- legacy HMAC key: without its key id that signature could no longer be verified.

BEGIN;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM close_evidences WHERE signing_key_id IS NOT NULL)
       OR EXISTS (SELECT 1 FROM financial_snapshots WHERE signing_key_id IS NOT NULL) THEN
        RAISE EXCEPTION '000026 down refused: evidence is signed under a recorded key id and would become unverifiable';
    END IF;
END
$$;

ALTER TABLE close_evidences DROP COLUMN IF EXISTS signing_key_id;
ALTER TABLE financial_snapshots DROP COLUMN IF EXISTS signing_key_id;

COMMIT;
