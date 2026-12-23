-- Migration 000034 down. Refused while any run records a reperformance: dropping the column would forget which run
-- re-performed which, and a resolved exception's reperformance is the evidence that the break was proved fixed.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM subledger_control_runs WHERE reperformance_of_run_id IS NOT NULL) THEN
        RAISE EXCEPTION '000034 down refused: control runs record reperformances';
    END IF;
END $$;

-- 000025's rule, without the column.
CREATE OR REPLACE FUNCTION reject_control_run_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'subledger_control_runs is append-only: % is not permitted', TG_OP;
    END IF;
    IF (NEW.control_run_id, NEW.tenant_id, NEW.legal_entity_id, NEW.fiscal_period,
        NEW.subledger, NEW.control_account_code, NEW.subledger_total_amount,
        NEW.gl_control_balance_amount, NEW.difference_amount, NEW.status,
        NEW.run_at, NEW.run_by_principal_id, NEW.book_id)
       IS DISTINCT FROM
       (OLD.control_run_id, OLD.tenant_id, OLD.legal_entity_id, OLD.fiscal_period,
        OLD.subledger, OLD.control_account_code, OLD.subledger_total_amount,
        OLD.gl_control_balance_amount, OLD.difference_amount, OLD.status,
        OLD.run_at, OLD.run_by_principal_id, OLD.book_id) THEN
        RAISE EXCEPTION 'subledger_control_runs finding is append-only; only certification may change';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP INDEX IF EXISTS idx_control_runs_one_reperformance;
ALTER TABLE subledger_control_runs DROP COLUMN IF EXISTS reperformance_of_run_id;
