-- Migration 000028: RunSubledgerControl claims an Idempotency-Key (tracker ID-01, SPEC_DEVIATIONS A11, ZS-ACC §22 "idempotency_key ...
-- request fingerprint retained"). Until now a retry after a lost response appended a SECOND control run for the same request, so the
-- period's control evidence could show two runs (and, for an EXCEPTION, two exception events) for one act. Same house table and rule
-- as 000021/000023/000024: one claim row per key, naming exactly one target.

ALTER TABLE command_idempotency
    ADD COLUMN subledger_control_run_id UUID REFERENCES subledger_control_runs(control_run_id);

ALTER TABLE command_idempotency
    DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency
    ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
        num_nonnulls(accrual_schedule_id, prepayment_schedule_id,
                     allocation_rule_version_id, fx_revaluation_run_id,
                     migration_batch_id, fiscal_period_id, subledger_control_run_id) = 1
    );

CREATE INDEX idx_command_idempotency_control_run ON command_idempotency (tenant_id, subledger_control_run_id);
