-- Migration 000029 down. Refused once any timer has fired: those rows are the record of which positions were told they
-- went stale, and when. Scheduled or cancelled timers only are dropped (positions keep being judged stale at read).
-- NO FORCE first: the owner then reads every tenant's rows, so the check below is not blinded by RLS.
ALTER TABLE IF EXISTS cash_position_stale_timers NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM cash_position_stale_timers WHERE status = 'FIRED') THEN
        RAISE EXCEPTION '000029 down refused: cash position stale timers have fired';
    END IF;
END $$;

DROP TABLE IF EXISTS cash_position_stale_timers;
DROP FUNCTION IF EXISTS guard_cash_position_stale_timer();
