-- Migration 000034: ACC-06 ReperformControl (tracker PC-04, SPEC_DEVIATIONS A1/B40).
--
-- The spec's state model is Planned -> Running -> Exception/Passed -> Reperformed -> Certified or Failed. A run that is
-- re-performed is named by the run that re-performed it: reperformance_of_run_id. A run is REPERFORMED when another run
-- names it, so the prior run's own row (its finding and certification) is not touched. One reperformance per run, so a
-- control's history is a single chain.
ALTER TABLE subledger_control_runs
    ADD COLUMN reperformance_of_run_id UUID REFERENCES subledger_control_runs(control_run_id);

CREATE UNIQUE INDEX idx_control_runs_one_reperformance
    ON subledger_control_runs (reperformance_of_run_id) WHERE reperformance_of_run_id IS NOT NULL;

-- 000025's append-only rule, with the new column part of the finding: which run a run re-performed never changes.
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
