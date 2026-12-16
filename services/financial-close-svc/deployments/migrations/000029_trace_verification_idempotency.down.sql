-- Migration 000029 down. Refused while a claim names a trace verification.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM command_idempotency WHERE trace_verification_id IS NOT NULL) THEN
        RAISE EXCEPTION '000029 down refused: idempotency claims name trace verifications';
    END IF;
END $$;
DROP INDEX IF EXISTS idx_command_idempotency_trace_verification;
ALTER TABLE command_idempotency DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
    num_nonnulls(accrual_schedule_id, prepayment_schedule_id, allocation_rule_version_id, fx_revaluation_run_id,
                 migration_batch_id, fiscal_period_id, subledger_control_run_id) = 1);
ALTER TABLE command_idempotency DROP COLUMN trace_verification_id;
