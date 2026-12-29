-- Migration 000031: the two ACC-16 snapshot creates claim an Idempotency-Key (tracker ID-01, SPEC_DEVIATIONS A11). A retry after a
-- lost response minted a second DRAFT snapshot; now it returns the first. Same house table and rule as 000021 to 000030.

ALTER TABLE command_idempotency
    ADD COLUMN financial_snapshot_id UUID REFERENCES financial_snapshots(snapshot_id);

ALTER TABLE command_idempotency
    DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency
    ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
        num_nonnulls(accrual_schedule_id, prepayment_schedule_id,
                     allocation_rule_version_id, fx_revaluation_run_id,
                     migration_batch_id, fiscal_period_id, subledger_control_run_id, trace_verification_id,
                     reopen_request_id, financial_snapshot_id) = 1
    );

CREATE INDEX idx_command_idempotency_financial_snapshot ON command_idempotency (tenant_id, financial_snapshot_id);
