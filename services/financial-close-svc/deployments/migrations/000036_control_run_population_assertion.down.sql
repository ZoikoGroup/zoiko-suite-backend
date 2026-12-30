-- Migration 000036 down: restores 000034's append-only rule and drops the label. Every run carries the same label, so
-- nothing is lost; a certification refused under 000036 stays unrecorded.
CREATE OR REPLACE FUNCTION reject_control_run_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'subledger_control_runs is append-only: % is not permitted', TG_OP;
    END IF;
    IF (NEW.control_run_id, NEW.tenant_id, NEW.legal_entity_id, NEW.fiscal_period,
        NEW.subledger, NEW.control_account_code, NEW.subledger_total_amount,
        NEW.gl_control_balance_amount, NEW.difference_amount, NEW.status,
        NEW.run_at, NEW.run_by_principal_id, NEW.book_id, NEW.reperformance_of_run_id)
       IS DISTINCT FROM
       (OLD.control_run_id, OLD.tenant_id, OLD.legal_entity_id, OLD.fiscal_period,
        OLD.subledger, OLD.control_account_code, OLD.subledger_total_amount,
        OLD.gl_control_balance_amount, OLD.difference_amount, OLD.status,
        OLD.run_at, OLD.run_by_principal_id, OLD.book_id, OLD.reperformance_of_run_id) THEN
        RAISE EXCEPTION 'subledger_control_runs finding is append-only; only certification may change';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE subledger_control_runs
    DROP CONSTRAINT IF EXISTS subledger_control_runs_certified_population_asserted,
    DROP CONSTRAINT IF EXISTS subledger_control_runs_population_assertion_known,
    DROP COLUMN IF EXISTS population_assertion;
