-- Refused while any authority reference exists: they are records of fact and are not discarded.
BEGIN;

DO $$
DECLARE n BIGINT;
BEGIN
    SELECT count(*) INTO n FROM permit_authority_references;
    IF n > 0 THEN
        RAISE EXCEPTION '000017 down refused: % authority references exist', n;
    END IF;
END $$;

DROP TABLE IF EXISTS permit_authority_references;
ALTER TABLE permit_evidence_verifications DROP CONSTRAINT IF EXISTS ck_pev_vault_check;
-- The vault columns are kept: dropping them would discard the recorded object version and recomputed digest.

COMMIT;
