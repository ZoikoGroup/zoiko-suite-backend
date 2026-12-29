-- Migration 000030: RequestReopen claims an Idempotency-Key (tracker ID-01, SPEC_DEVIATIONS A11). A retry after a lost response was
-- answered 409 reopen_request_pending (the first attempt's own pending request blocked it), so a client could not tell "my request
-- exists" from "someone else's does". Now the retry returns the request it created. Same house table and rule as 000021 to 000029.

ALTER TABLE command_idempotency
    ADD COLUMN reopen_request_id UUID REFERENCES period_reopen_requests(request_id);

ALTER TABLE command_idempotency
    DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency
    ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
        num_nonnulls(accrual_schedule_id, prepayment_schedule_id,
                     allocation_rule_version_id, fx_revaluation_run_id,
                     migration_batch_id, fiscal_period_id, subledger_control_run_id, trace_verification_id,
                     reopen_request_id) = 1
    );

CREATE INDEX idx_command_idempotency_reopen_request ON command_idempotency (tenant_id, reopen_request_id);
