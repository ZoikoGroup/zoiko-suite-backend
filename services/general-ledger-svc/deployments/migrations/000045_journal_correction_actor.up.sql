-- Migration: 000045_journal_correction_actor.up.sql
--
-- Tracker TR-05d4b (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B35). A workload (treasury-svc) now posts linked
-- corrections under its own identity, so the principal that created a correction is no longer always the person
-- accountable for it. Q12: "persist verifier/accountable actor separately from service principal".
--
-- accountable_actor_id: the person accountable. A person posting a correction is its accountable actor (written equal to
--   created_by_principal_id); a workload names the person. NULL only on corrections recorded before this migration,
--   which a person posted (read as created_by_principal_id).
-- created_by_workload: the workload that posted it as created_by_principal_id; NULL when a person did. A workload's
--   correction always names an accountable person other than the workload principal.
--
-- The NOT NULL rule for new rows is NOT VALID: enforced on every insert from now on, not checked against the rows
-- already recorded (journal_corrections is append-only; its history is not rewritten). A row inserted with no
-- accountable actor and no workload is a person's, so it names its creator (default_journal_correction_actor): code
-- deployed before this migration keeps posting during a rolling deploy, and the rule holds for every new row.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE journal_corrections
    ADD COLUMN accountable_actor_id VARCHAR(255),
    ADD COLUMN created_by_workload  VARCHAR(128);

ALTER TABLE journal_corrections
    ADD CONSTRAINT journal_correction_accountable_actor CHECK (
        accountable_actor_id IS NULL OR (btrim(accountable_actor_id) <> '' AND accountable_actor_id = btrim(accountable_actor_id))),
    ADD CONSTRAINT journal_correction_workload CHECK (
        created_by_workload IS NULL
        OR (btrim(created_by_workload) <> '' AND accountable_actor_id IS NOT NULL AND accountable_actor_id <> created_by_principal_id)),
    ADD CONSTRAINT journal_correction_accountable_recorded CHECK (accountable_actor_id IS NOT NULL) NOT VALID;

CREATE OR REPLACE FUNCTION default_journal_correction_actor() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.accountable_actor_id IS NULL AND NEW.created_by_workload IS NULL THEN
        NEW.accountable_actor_id := NEW.created_by_principal_id;
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER trg_default_journal_correction_actor BEFORE INSERT ON journal_corrections
    FOR EACH ROW EXECUTE FUNCTION default_journal_correction_actor();

COMMIT;
