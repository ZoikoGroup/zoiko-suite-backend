-- Migration 000036: ACC-06 totals comparisons are diagnostics (tracker PC-05 D3, SPEC_DEVIATIONS A2/B42).
--
-- CTO directive ZS-FIN-CTO-002 D3: "Keep existing total comparison only as diagnostic marked POPULATION_NOT_ASSERTED,
-- never certify or satisfy required control ... No hard-close/compliance assertion for missing required population."
-- Every run ACC-06 has measured compares live subledger totals (or live counts) with no cut-off population, so every run,
-- past and future, is POPULATION_NOT_ASSERTED. The CHECK admits no other value until runs are projected from the
-- ZS-CONTROL engine's frozen populations (PC-05 D1/D2), so no write can claim an assertion that was never made.
ALTER TABLE subledger_control_runs
    ADD COLUMN population_assertion VARCHAR(32) NOT NULL DEFAULT 'POPULATION_NOT_ASSERTED';

ALTER TABLE subledger_control_runs
    ADD CONSTRAINT subledger_control_runs_population_assertion_known
    CHECK (population_assertion IN ('POPULATION_NOT_ASSERTED'));

-- A run without an asserted population is never certified from now on. NOT VALID: runs certified before this migration
-- keep their history (the close gate no longer relies on them); every new certification is checked.
ALTER TABLE subledger_control_runs
    ADD CONSTRAINT subledger_control_runs_certified_population_asserted
    CHECK (certification_status IS DISTINCT FROM 'CERTIFIED' OR population_assertion <> 'POPULATION_NOT_ASSERTED') NOT VALID;

-- 000034's append-only rule, with the label part of the finding: it never changes.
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
