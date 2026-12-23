-- Migration: 000013_correction_accountable_actor.up.sql
--
-- TR-05d4b (CTO directive ZS-FIN-CTO-003 Q12, SPEC_DEVIATIONS B18): treasury-svc now opens corrections and records
-- their legs under its own workload identity, so the principal that wrote a row is no longer always the person
-- accountable for it. Q12: "persist verifier/accountable actor separately from service principal".
--
-- accountable_actor_id: the person accountable. A person writing a row is its accountable actor; a workload names
--   the person. NULL only on rows recorded before this migration, which a person wrote (read as the creator).
-- created_by_workload / recorded_by_workload: the workload that wrote the row as its principal; NULL for a person.
--   A workload's row always names an accountable person other than the workload principal.
--
-- The NOT NULL rule is NOT VALID: enforced on every insert from now on, not checked against the rows already recorded
-- (both tables are append-only; history is not rewritten). A row inserted with neither an accountable actor nor a
-- workload is a person's and names its creator (intercompany_correction_default_actor), so code deployed before this
-- migration keeps working during a rolling deploy.

ALTER TABLE intercompany_corrections
    ADD COLUMN accountable_actor_id VARCHAR(255),
    ADD COLUMN created_by_workload  VARCHAR(128);

ALTER TABLE intercompany_corrections
    ADD CONSTRAINT chk_intercompany_correction_accountable_actor CHECK (
        accountable_actor_id IS NULL OR (btrim(accountable_actor_id) <> '' AND accountable_actor_id = btrim(accountable_actor_id))),
    ADD CONSTRAINT chk_intercompany_correction_workload CHECK (
        created_by_workload IS NULL
        OR (btrim(created_by_workload) <> '' AND accountable_actor_id IS NOT NULL AND accountable_actor_id <> created_by_principal_id)),
    ADD CONSTRAINT chk_intercompany_correction_accountable_recorded CHECK (accountable_actor_id IS NOT NULL) NOT VALID;

ALTER TABLE intercompany_correction_legs
    ADD COLUMN accountable_actor_id VARCHAR(255),
    ADD COLUMN recorded_by_workload VARCHAR(128);

ALTER TABLE intercompany_correction_legs
    ADD CONSTRAINT chk_intercompany_correction_leg_accountable_actor CHECK (
        accountable_actor_id IS NULL OR (btrim(accountable_actor_id) <> '' AND accountable_actor_id = btrim(accountable_actor_id))),
    ADD CONSTRAINT chk_intercompany_correction_leg_workload CHECK (
        recorded_by_workload IS NULL
        OR (btrim(recorded_by_workload) <> '' AND accountable_actor_id IS NOT NULL AND accountable_actor_id <> recorded_by_principal_id)),
    ADD CONSTRAINT chk_intercompany_correction_leg_accountable_recorded CHECK (accountable_actor_id IS NOT NULL) NOT VALID;

CREATE OR REPLACE FUNCTION intercompany_correction_default_actor()
RETURNS trigger AS $$
BEGIN
    IF TG_TABLE_NAME = 'intercompany_corrections' THEN
        IF NEW.accountable_actor_id IS NULL AND NEW.created_by_workload IS NULL THEN
            NEW.accountable_actor_id := NEW.created_by_principal_id;
        END IF;
    ELSIF NEW.accountable_actor_id IS NULL AND NEW.recorded_by_workload IS NULL THEN
        NEW.accountable_actor_id := NEW.recorded_by_principal_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- Named to run before the guards (triggers of one event fire in name order); the guards read no actor column.
CREATE TRIGGER trigger_a_intercompany_correction_default_actor
    BEFORE INSERT ON intercompany_corrections
    FOR EACH ROW EXECUTE FUNCTION intercompany_correction_default_actor();
CREATE TRIGGER trigger_a_intercompany_correction_leg_default_actor
    BEFORE INSERT ON intercompany_correction_legs
    FOR EACH ROW EXECUTE FUNCTION intercompany_correction_default_actor();
