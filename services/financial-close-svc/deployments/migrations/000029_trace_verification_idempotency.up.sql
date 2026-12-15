-- Migration 000029: VerifyTracePath claims an Idempotency-Key (tracker ID-01, SPEC_DEVIATIONS A11). A retry after a lost response
-- recorded a SECOND verification of the same check; now it returns the first one. Same house table and rule as 000021 to 000028.

ALTER TABLE command_idempotency
    ADD COLUMN trace_verification_id UUID REFERENCES lineage_trace_verifications(verification_id);

ALTER TABLE command_idempotency
    DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency
    ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
        num_nonnulls(accrual_schedule_id, prepayment_schedule_id,
                     allocation_rule_version_id, fx_revaluation_run_id,
                     migration_batch_id, fiscal_period_id, subledger_control_run_id, trace_verification_id) = 1
    );

CREATE INDEX idx_command_idempotency_trace_verification ON command_idempotency (tenant_id, trace_verification_id);
