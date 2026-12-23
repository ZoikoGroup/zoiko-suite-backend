-- Migration: 000012_intercompany_corrections.down.sql
--
-- Manual rollback only, and refused while any correction is recorded: the
-- corrections are the only link between a pair and the general-ledger
-- journals that corrected it. FORCE row level security is lifted first so the
-- check sees every tenant's rows when run by the table owner (with FORCE on
-- and no app.tenant_id the count would see nothing and the drop would go
-- ahead); a refusal rolls the lift back with the rest of the migration.

DO $$
BEGIN
    ALTER TABLE intercompany_corrections NO FORCE ROW LEVEL SECURITY;
    ALTER TABLE intercompany_correction_legs NO FORCE ROW LEVEL SECURITY;
    IF EXISTS (SELECT 1 FROM intercompany_corrections) OR EXISTS (SELECT 1 FROM intercompany_correction_legs) THEN
        RAISE EXCEPTION 'cannot roll back 000012: intercompany corrections exist';
    END IF;
END $$;

DROP TRIGGER IF EXISTS trigger_intercompany_entry_corrected_guard ON intercompany_entries;
DROP TABLE IF EXISTS intercompany_correction_legs;
DROP TABLE IF EXISTS intercompany_corrections;
DROP FUNCTION IF EXISTS intercompany_entry_corrected_guard();
DROP FUNCTION IF EXISTS intercompany_correction_leg_guard();
DROP FUNCTION IF EXISTS intercompany_correction_guard();
