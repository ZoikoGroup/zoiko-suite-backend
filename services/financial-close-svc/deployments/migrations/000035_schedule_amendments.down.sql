-- Migration 000035 down. Refused while any amendment exists: dropping the table would forget who requested and who
-- approved each change of a schedule's terms, and the version a recognized amount was computed from.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM schedule_amendments) THEN
        RAISE EXCEPTION '000035 down refused: schedule amendments are recorded';
    END IF;
END $$;

DROP INDEX IF EXISTS idx_command_idempotency_schedule_amendment;
ALTER TABLE command_idempotency DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
    num_nonnulls(accrual_schedule_id, prepayment_schedule_id, allocation_rule_version_id, fx_revaluation_run_id,
                 migration_batch_id, fiscal_period_id, subledger_control_run_id, trace_verification_id, reopen_request_id,
                 financial_snapshot_id) = 1);
ALTER TABLE command_idempotency DROP COLUMN schedule_amendment_id;

DROP TRIGGER IF EXISTS trg_accrual_schedules_terms ON accrual_schedules;
DROP TRIGGER IF EXISTS trg_prepayment_schedules_terms ON prepayment_schedules;
DROP FUNCTION IF EXISTS guard_schedule_terms_change();

DROP TABLE schedule_amendments;
DROP FUNCTION IF EXISTS guard_schedule_amendment_mutation();

-- The instance tables are append-only (000005, 000006): dropping a column is DDL, not an UPDATE, so their triggers allow it.
ALTER TABLE accrual_recognition_instances    DROP COLUMN schedule_version;
ALTER TABLE prepayment_recognition_instances DROP COLUMN schedule_version;
ALTER TABLE accrual_schedules    DROP COLUMN schedule_version;
ALTER TABLE prepayment_schedules DROP COLUMN schedule_version;
