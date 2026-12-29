-- Reverting 000036 restores 000035's list of pending reasons. A return pending for treasury's workload identity would
-- violate it, and rewriting its reason would misstate why it waits: refused while one is. Row security is lifted around
-- the check so the table owner sees every tenant's rows (FORCE would show it none and let the revert through).
ALTER TABLE treasury_transfer_returns NO FORCE ROW LEVEL SECURITY;

DO $$
DECLARE
    waiting BIGINT;
BEGIN
    SELECT count(*) INTO waiting FROM treasury_transfer_returns
     WHERE correction_pending_reason IN ('WORKLOAD_IDENTITY_REFUSED', 'WORKLOAD_IDENTITY_UNAVAILABLE');
    IF waiting > 0 THEN
        RAISE EXCEPTION '000036 down refused: % transfer return(s) are pending on treasury''s workload identity; correct them first', waiting;
    END IF;
END $$;

ALTER TABLE treasury_transfer_returns FORCE ROW LEVEL SECURITY;

ALTER TABLE treasury_transfer_returns
    DROP CONSTRAINT transfer_return_correction_pending,
    ADD CONSTRAINT transfer_return_correction_pending CHECK (
        (status = 'CORRECTION_PENDING') = (correction_pending_reason IS NOT NULL)
        AND (correction_pending_reason IS NULL OR correction_pending_reason IN (
            'BREAKDOWN_MISSING', 'FEE_BEARER_NOT_SUPPORTED', 'FEE_WITHOUT_JOURNAL', 'NO_ORIGINAL_JOURNAL',
            'ORIGINAL_UNRECOGNISED', 'PERIOD_CLOSED', 'PERIOD_UNAVAILABLE', 'MAPPING_MISSING', 'GL_REFUSED',
            'GL_UNAVAILABLE', 'IC_REFUSED', 'IC_UNAVAILABLE')));
