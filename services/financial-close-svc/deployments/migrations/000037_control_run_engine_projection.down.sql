-- Migration 000037 down: refused once an engine projection is recorded (reverting would erase which engine run, rule
-- version and frozen populations a control relied on). Without one, restores 000036's rule and label CHECK.
ALTER TABLE subledger_control_runs NO FORCE ROW LEVEL SECURITY;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM subledger_control_runs WHERE engine_run_id IS NOT NULL) THEN
        RAISE EXCEPTION '000037 down refused: control runs record engine projections';
    END IF;
END $$;

ALTER TABLE subledger_control_runs FORCE ROW LEVEL SECURITY;

CREATE OR REPLACE FUNCTION reject_control_run_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'subledger_control_runs is append-only: % is not permitted', TG_OP;
    END IF;
    IF (NEW.control_run_id, NEW.tenant_id, NEW.legal_entity_id, NEW.fiscal_period,
        NEW.subledger, NEW.control_account_code, NEW.subledger_total_amount,
        NEW.gl_control_balance_amount, NEW.difference_amount, NEW.status,
        NEW.run_at, NEW.run_by_principal_id, NEW.book_id, NEW.reperformance_of_run_id, NEW.population_assertion)
       IS DISTINCT FROM
       (OLD.control_run_id, OLD.tenant_id, OLD.legal_entity_id, OLD.fiscal_period,
        OLD.subledger, OLD.control_account_code, OLD.subledger_total_amount,
        OLD.gl_control_balance_amount, OLD.difference_amount, OLD.status,
        OLD.run_at, OLD.run_by_principal_id, OLD.book_id, OLD.reperformance_of_run_id, OLD.population_assertion) THEN
        RAISE EXCEPTION 'subledger_control_runs finding is append-only; only certification may change';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP INDEX IF EXISTS idx_subledger_control_runs_engine_run;

ALTER TABLE subledger_control_runs
    DROP CONSTRAINT IF EXISTS subledger_control_runs_engine_not_certified_here,
    DROP CONSTRAINT IF EXISTS subledger_control_runs_engine_projection_shape,
    DROP CONSTRAINT IF EXISTS subledger_control_runs_asserted_from_engine,
    DROP CONSTRAINT IF EXISTS subledger_control_runs_population_assertion_known,
    ADD CONSTRAINT subledger_control_runs_population_assertion_known
        CHECK (population_assertion IN ('POPULATION_NOT_ASSERTED')),
    DROP COLUMN IF EXISTS engine_populations,
    DROP COLUMN IF EXISTS engine_prior_run_id,
    DROP COLUMN IF EXISTS engine_run_version,
    DROP COLUMN IF EXISTS engine_certification_state,
    DROP COLUMN IF EXISTS engine_result_state,
    DROP COLUMN IF EXISTS engine_lifecycle_state,
    DROP COLUMN IF EXISTS engine_rule_digest,
    DROP COLUMN IF EXISTS engine_rule_version,
    DROP COLUMN IF EXISTS engine_control_code,
    DROP COLUMN IF EXISTS engine_run_id;
