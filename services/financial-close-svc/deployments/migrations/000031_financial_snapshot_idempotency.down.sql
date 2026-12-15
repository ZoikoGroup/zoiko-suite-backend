-- Migration 000031 down. Refused while a claim names a financial snapshot.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM command_idempotency WHERE financial_snapshot_id IS NOT NULL) THEN
        RAISE EXCEPTION '000031 down refused: idempotency claims name financial snapshots';
    END IF;
END $$;
DROP INDEX IF EXISTS idx_command_idempotency_financial_snapshot;
ALTER TABLE command_idempotency DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
    num_nonnulls(accrual_schedule_id, prepayment_schedule_id, allocation_rule_version_id, fx_revaluation_run_id,
                 migration_batch_id, fiscal_period_id, subledger_control_run_id, trace_verification_id, reopen_request_id) = 1);
ALTER TABLE command_idempotency DROP COLUMN financial_snapshot_id;
