-- Migration 000037: ACC-06's AP and AR controls are projections of the ZS-CONTROL engine's runs (tracker PC-05a; CTO
-- directive ZS-FIN-CTO-002 D1/D2). financial-control-svc owns the frozen population, the result, exceptions,
-- reperformance and certification of FIN-CTRL-001 (AR to GL) and FIN-CTRL-002 (AP to GL). An ACC-06 run that mirrors one
-- records the engine run's id, rule version and digest, its three states and version, and a reference to each side's
-- frozen population (id, count, control totals, hash, source watermark): never the records, never a competing result.
--
-- Only such a run may say POPULATION_ASSERTED (000036 admitted only POPULATION_NOT_ASSERTED). It is never certified in
-- ACC-06: its certification is the engine's, read again live at hard close.
ALTER TABLE subledger_control_runs
    ADD COLUMN engine_run_id              TEXT,
    ADD COLUMN engine_control_code        VARCHAR(16),
    ADD COLUMN engine_rule_version        INT,
    ADD COLUMN engine_rule_digest         TEXT,
    ADD COLUMN engine_lifecycle_state     VARCHAR(32),
    ADD COLUMN engine_result_state        VARCHAR(40),
    ADD COLUMN engine_certification_state VARCHAR(32),
    ADD COLUMN engine_run_version         INT,
    ADD COLUMN engine_prior_run_id        TEXT,
    ADD COLUMN engine_populations         JSONB;

ALTER TABLE subledger_control_runs
    DROP CONSTRAINT subledger_control_runs_population_assertion_known,
    ADD CONSTRAINT subledger_control_runs_population_assertion_known
        CHECK (population_assertion IN ('POPULATION_NOT_ASSERTED', 'POPULATION_ASSERTED')),
    -- Asserted only from the engine.
    ADD CONSTRAINT subledger_control_runs_asserted_from_engine
        CHECK (population_assertion <> 'POPULATION_ASSERTED' OR engine_run_id IS NOT NULL),
    -- A projection is whole, of the engine control its subledger maps to, and not an ACC-06 reperformance.
    ADD CONSTRAINT subledger_control_runs_engine_projection_shape
        CHECK (
            (engine_run_id IS NULL AND engine_control_code IS NULL AND engine_rule_version IS NULL AND engine_rule_digest IS NULL
                AND engine_lifecycle_state IS NULL AND engine_result_state IS NULL AND engine_certification_state IS NULL
                AND engine_run_version IS NULL AND engine_prior_run_id IS NULL AND engine_populations IS NULL)
            -- COALESCE: a NULL anywhere in a projection must refuse it, not pass the CHECK as unknown.
            OR COALESCE((btrim(engine_run_id) <> ''
                AND ((subledger = 'AR' AND engine_control_code = 'FIN-CTRL-001') OR (subledger = 'AP' AND engine_control_code = 'FIN-CTRL-002'))
                AND engine_rule_version >= 1 AND engine_run_version >= 1
                AND engine_lifecycle_state IS NOT NULL AND engine_result_state IS NOT NULL AND engine_certification_state IS NOT NULL
                AND jsonb_typeof(engine_populations) = 'array' AND reperformance_of_run_id IS NULL), false)),
    -- No second certification: an engine projection is certified in the engine, never here.
    ADD CONSTRAINT subledger_control_runs_engine_not_certified_here
        CHECK (engine_run_id IS NULL OR certification_status IS NULL);

-- The finding, now with what was projected, stays append-only; only certification may change.
CREATE OR REPLACE FUNCTION reject_control_run_mutation()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'subledger_control_runs is append-only: % is not permitted', TG_OP;
    END IF;
    IF (NEW.control_run_id, NEW.tenant_id, NEW.legal_entity_id, NEW.fiscal_period,
        NEW.subledger, NEW.control_account_code, NEW.subledger_total_amount,
        NEW.gl_control_balance_amount, NEW.difference_amount, NEW.status,
        NEW.run_at, NEW.run_by_principal_id, NEW.book_id, NEW.reperformance_of_run_id, NEW.population_assertion,
        NEW.engine_run_id, NEW.engine_control_code, NEW.engine_rule_version, NEW.engine_rule_digest,
        NEW.engine_lifecycle_state, NEW.engine_result_state, NEW.engine_certification_state, NEW.engine_run_version,
        NEW.engine_prior_run_id, NEW.engine_populations)
       IS DISTINCT FROM
       (OLD.control_run_id, OLD.tenant_id, OLD.legal_entity_id, OLD.fiscal_period,
        OLD.subledger, OLD.control_account_code, OLD.subledger_total_amount,
        OLD.gl_control_balance_amount, OLD.difference_amount, OLD.status,
        OLD.run_at, OLD.run_by_principal_id, OLD.book_id, OLD.reperformance_of_run_id, OLD.population_assertion,
        OLD.engine_run_id, OLD.engine_control_code, OLD.engine_rule_version, OLD.engine_rule_digest,
        OLD.engine_lifecycle_state, OLD.engine_result_state, OLD.engine_certification_state, OLD.engine_run_version,
        OLD.engine_prior_run_id, OLD.engine_populations) THEN
        RAISE EXCEPTION 'subledger_control_runs finding is append-only; only certification may change';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE INDEX idx_subledger_control_runs_engine_run ON subledger_control_runs (tenant_id, engine_run_id) WHERE engine_run_id IS NOT NULL;
