-- Down for 000044. Refused once a correction is recorded: the correcting journals are posted ledger facts, and without
-- their links the ledger would hold journals that reverse others with nothing saying so (and the residual of every
-- corrected line would be lost). Row security is lifted around the count, which otherwise sees no rows and passes.
BEGIN;

DO $$
DECLARE
    n BIGINT;
BEGIN
    ALTER TABLE journal_corrections NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO n FROM journal_corrections;
    ALTER TABLE journal_corrections FORCE ROW LEVEL SECURITY;
    IF n > 0 THEN
        RAISE EXCEPTION 'cannot roll back 000044: % journal correction(s) are recorded', n;
    END IF;
END $$;

DROP TRIGGER IF EXISTS trg_guard_reversal_of_corrected_journal ON journal_headers;
DROP TABLE journal_correction_allocations;
DROP TABLE journal_corrections;
DROP FUNCTION IF EXISTS guard_reversal_of_corrected_journal();
DROP FUNCTION IF EXISTS reject_journal_correction_mutation();
DROP FUNCTION IF EXISTS guard_journal_correction();
DROP FUNCTION IF EXISTS guard_journal_correction_allocation();

COMMIT;
