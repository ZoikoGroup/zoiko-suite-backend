-- Migration 000028 down. Refused while a claim names a control run (dropping it would forget which key produced which run).
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM command_idempotency WHERE subledger_control_run_id IS NOT NULL) THEN
        RAISE EXCEPTION '000028 down refused: idempotency claims name subledger control runs';
    END IF;
END $$;
DROP INDEX IF EXISTS idx_command_idempotency_control_run;
ALTER TABLE command_idempotency DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
    num_nonnulls(accrual_schedule_id, prepayment_schedule_id, allocation_rule_version_id, fx_revaluation_run_id,
                 migration_batch_id, fiscal_period_id) = 1);
ALTER TABLE command_idempotency DROP COLUMN subledger_control_run_id;
