-- Rollback of 016. Refused once any rail calendar profile has been approved: an approved profile (ACTIVE, or REVOKED or
-- SUPERSEDED after it) is the evidence a payment approval or dispatch was checked against, and dropping it would destroy
-- that evidence. Roll back only while every profile is still pending or rejected; otherwise fix forward.
-- The btree_gist extension is left installed: other objects may use it.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
DECLARE approved_n bigint;
BEGIN
    IF to_regclass('bank_rail_calendar_profiles') IS NULL THEN
        RETURN;
    END IF;
    -- Counted as the table owner across every tenant: FORCE is lifted for the count and restored below.
    ALTER TABLE bank_rail_calendar_profiles NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO approved_n FROM bank_rail_calendar_profiles WHERE status IN ('ACTIVE', 'REVOKED', 'SUPERSEDED');
    ALTER TABLE bank_rail_calendar_profiles FORCE ROW LEVEL SECURITY;
    IF approved_n > 0 THEN
        RAISE EXCEPTION '016 down refused: % rail calendar profile(s) were approved; they are the evidence payments were checked against', approved_n;
    END IF;
END $$;

DROP TABLE IF EXISTS bank_rail_calendar_profiles;
DROP FUNCTION IF EXISTS guard_bank_rail_calendar_profile();

COMMIT;
