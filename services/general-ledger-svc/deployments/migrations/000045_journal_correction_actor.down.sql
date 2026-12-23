-- Migration: 000045_journal_correction_actor.down.sql
--
-- Refused once a workload has posted a correction, or a correction names an accountable person other than its
-- creator: dropping the columns would erase who was accountable for a posted correction. Row security is lifted
-- around the check (as in 000044), which as the table owner otherwise sees no rows and passes.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
DECLARE
    n BIGINT;
BEGIN
    ALTER TABLE journal_corrections NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO n FROM journal_corrections
     WHERE created_by_workload IS NOT NULL
        OR (accountable_actor_id IS NOT NULL AND accountable_actor_id <> created_by_principal_id);
    ALTER TABLE journal_corrections FORCE ROW LEVEL SECURITY;
    IF n > 0 THEN
        RAISE EXCEPTION '000045 down refused: % correction(s) record an accountable actor apart from their creator', n;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS trg_default_journal_correction_actor ON journal_corrections;
DROP FUNCTION IF EXISTS default_journal_correction_actor();

ALTER TABLE journal_corrections
    DROP CONSTRAINT IF EXISTS journal_correction_accountable_recorded,
    DROP CONSTRAINT IF EXISTS journal_correction_workload,
    DROP CONSTRAINT IF EXISTS journal_correction_accountable_actor,
    DROP COLUMN IF EXISTS created_by_workload,
    DROP COLUMN IF EXISTS accountable_actor_id;

COMMIT;
