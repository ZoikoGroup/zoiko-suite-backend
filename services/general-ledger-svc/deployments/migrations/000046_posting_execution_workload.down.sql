-- Migration: 000046_posting_execution_workload.down.sql
--
-- Refused once a workload has recorded a posting execution: dropping the columns would erase which journals a
-- workload posted and on whose authority. Row security is lifted around the check (as in 000045), which as the table
-- owner otherwise sees no rows and passes.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
DECLARE
    n BIGINT;
BEGIN
    ALTER TABLE posting_executions NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO n FROM posting_executions WHERE created_by_workload IS NOT NULL OR lineage IS NOT NULL;
    ALTER TABLE posting_executions FORCE ROW LEVEL SECURITY;
    IF n > 0 THEN
        RAISE EXCEPTION '000046 down refused: % posting execution(s) were recorded by a workload', n;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS trg_posting_execution_provenance_immutable ON posting_executions;
DROP FUNCTION IF EXISTS posting_execution_provenance_immutable();

ALTER TABLE posting_executions
    DROP CONSTRAINT IF EXISTS posting_execution_lineage,
    DROP CONSTRAINT IF EXISTS posting_execution_workload,
    DROP COLUMN IF EXISTS lineage,
    DROP COLUMN IF EXISTS created_by_workload;

COMMIT;
