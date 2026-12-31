-- Optional optimistic concurrency, uniform across the legal services.
--
-- The aggregates with lifecycle commands (clauses, contract_templates, clause_deviation_rules) carry a row_version
-- that the database bumps on every UPDATE, so no code path can forget to. It is separate from the `version` column
-- (the clause/template content version). Callers may send expected_version on a state-changing command; the store
-- compares it with this value under the row lock. clause_versions is history and is not touched.
BEGIN;

CREATE OR REPLACE FUNCTION bump_row_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE clauses ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE contract_templates ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE clause_deviation_rules ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;

DROP TRIGGER IF EXISTS trg_clauses_row_version ON clauses;
CREATE TRIGGER trg_clauses_row_version BEFORE UPDATE ON clauses
    FOR EACH ROW EXECUTE FUNCTION bump_row_version();
DROP TRIGGER IF EXISTS trg_contract_templates_row_version ON contract_templates;
CREATE TRIGGER trg_contract_templates_row_version BEFORE UPDATE ON contract_templates
    FOR EACH ROW EXECUTE FUNCTION bump_row_version();
DROP TRIGGER IF EXISTS trg_clause_deviation_rules_row_version ON clause_deviation_rules;
CREATE TRIGGER trg_clause_deviation_rules_row_version BEFORE UPDATE ON clause_deviation_rules
    FOR EACH ROW EXECUTE FUNCTION bump_row_version();

COMMIT;
