-- Migration: 000014_entry_created_by_workload.down.sql
--
-- Refused once a workload has created a pair: dropping the column would erase which pairs a workload created. FORCE
-- row level security is lifted around the check, as in 000013, so the table's owner sees every tenant's rows if it is
-- ever forced; a refusal rolls the lift back.

DO $$
DECLARE
    n BIGINT;
    forced BOOLEAN;
BEGIN
    SELECT relforcerowsecurity INTO forced FROM pg_class WHERE oid = 'intercompany_entries'::regclass;
    ALTER TABLE intercompany_entries NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO n FROM intercompany_entries WHERE created_by_workload IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'cannot roll back 000014: % intercompany pair(s) were created by a workload', n;
    END IF;
    IF forced THEN
        ALTER TABLE intercompany_entries FORCE ROW LEVEL SECURITY;
    END IF;
END $$;

DROP TRIGGER IF EXISTS trigger_intercompany_entry_creator_immutable ON intercompany_entries;
DROP FUNCTION IF EXISTS intercompany_entry_creator_immutable();

ALTER TABLE intercompany_entries
    DROP CONSTRAINT IF EXISTS chk_intercompany_entry_workload,
    DROP COLUMN IF EXISTS created_by_workload;
