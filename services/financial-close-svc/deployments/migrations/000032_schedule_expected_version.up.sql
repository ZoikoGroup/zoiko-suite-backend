-- Migration 000032: expected_version on the commands that change an APPROVED/ACTIVE accrual or prepayment schedule (tracker ID-01,
-- SPEC_DEVIATIONS A11; ZS-ACC §22 "expected_version | Required for mutable pre-posting state transitions").
-- Amend/Cancel (ACC-07) and Modify/Terminate (ACC-08) act on a schedule whose CONTENT can change while its status does not
-- (an approved schedule can be amended again), so the status guard alone let a second amender overwrite the first unseen. Every
-- schedule now carries a version the database advances on every update; those four commands must name the version they read.

ALTER TABLE accrual_schedules    ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE prepayment_schedules ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1;

-- The database owns the counter: a caller can neither set it nor keep it still.
CREATE OR REPLACE FUNCTION advance_schedule_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.version := OLD.version + 1;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_accrual_schedules_version ON accrual_schedules;
CREATE TRIGGER trg_accrual_schedules_version BEFORE UPDATE ON accrual_schedules
    FOR EACH ROW EXECUTE FUNCTION advance_schedule_version();
DROP TRIGGER IF EXISTS trg_prepayment_schedules_version ON prepayment_schedules;
CREATE TRIGGER trg_prepayment_schedules_version BEFORE UPDATE ON prepayment_schedules
    FOR EACH ROW EXECUTE FUNCTION advance_schedule_version();
