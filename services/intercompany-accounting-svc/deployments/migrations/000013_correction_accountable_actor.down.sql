-- Migration: 000013_correction_accountable_actor.down.sql
--
-- Refused once a workload has written a correction or leg, or a row names an accountable person other than the
-- principal that wrote it: dropping the columns would erase who was accountable. FORCE row level security is lifted
-- around the check, as in 000012, so the table owner sees every tenant's rows; a refusal rolls the lift back.

DO $$
BEGIN
    ALTER TABLE intercompany_corrections NO FORCE ROW LEVEL SECURITY;
    ALTER TABLE intercompany_correction_legs NO FORCE ROW LEVEL SECURITY;
    IF EXISTS (SELECT 1 FROM intercompany_corrections
                WHERE created_by_workload IS NOT NULL
                   OR (accountable_actor_id IS NOT NULL AND accountable_actor_id <> created_by_principal_id))
       OR EXISTS (SELECT 1 FROM intercompany_correction_legs
                WHERE recorded_by_workload IS NOT NULL
                   OR (accountable_actor_id IS NOT NULL AND accountable_actor_id <> recorded_by_principal_id)) THEN
        RAISE EXCEPTION 'cannot roll back 000013: intercompany corrections record an accountable actor apart from their writer';
    END IF;
    ALTER TABLE intercompany_corrections FORCE ROW LEVEL SECURITY;
    ALTER TABLE intercompany_correction_legs FORCE ROW LEVEL SECURITY;
END $$;

DROP TRIGGER IF EXISTS trigger_a_intercompany_correction_leg_default_actor ON intercompany_correction_legs;
DROP TRIGGER IF EXISTS trigger_a_intercompany_correction_default_actor ON intercompany_corrections;
DROP FUNCTION IF EXISTS intercompany_correction_default_actor();

ALTER TABLE intercompany_correction_legs
    DROP CONSTRAINT IF EXISTS chk_intercompany_correction_leg_accountable_recorded,
    DROP CONSTRAINT IF EXISTS chk_intercompany_correction_leg_workload,
    DROP CONSTRAINT IF EXISTS chk_intercompany_correction_leg_accountable_actor,
    DROP COLUMN IF EXISTS recorded_by_workload,
    DROP COLUMN IF EXISTS accountable_actor_id;

ALTER TABLE intercompany_corrections
    DROP CONSTRAINT IF EXISTS chk_intercompany_correction_accountable_recorded,
    DROP CONSTRAINT IF EXISTS chk_intercompany_correction_workload,
    DROP CONSTRAINT IF EXISTS chk_intercompany_correction_accountable_actor,
    DROP COLUMN IF EXISTS created_by_workload,
    DROP COLUMN IF EXISTS accountable_actor_id;
