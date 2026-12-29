-- Down for 000039. Refused once any mode is recorded: a mode row is the evidence of how a close was gated, and dropping it
-- would leave closes whose reliance names a mode version that no longer exists. close_gate_modes is under FORCE RLS, so
-- the count runs with row security off (otherwise it would see no rows and pass).
DO $$
DECLARE
    n BIGINT;
BEGIN
    ALTER TABLE close_gate_modes NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO n FROM close_gate_modes;
    ALTER TABLE close_gate_modes FORCE ROW LEVEL SECURITY;
    IF n > 0 THEN
        RAISE EXCEPTION 'cannot roll back 000039: % close gate mode(s) are recorded', n;
    END IF;
END $$;

DROP INDEX IF EXISTS idx_command_idempotency_close_gate_mode;
ALTER TABLE command_idempotency DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
    num_nonnulls(accrual_schedule_id, prepayment_schedule_id, allocation_rule_version_id, fx_revaluation_run_id,
                 migration_batch_id, fiscal_period_id, subledger_control_run_id, trace_verification_id, reopen_request_id,
                 financial_snapshot_id, schedule_amendment_id) = 1);
ALTER TABLE command_idempotency DROP COLUMN close_gate_mode_id;

DROP TABLE close_gate_modes;
DROP FUNCTION IF EXISTS guard_close_gate_mode_approval();
DROP FUNCTION IF EXISTS guard_close_gate_mode_mutation();
