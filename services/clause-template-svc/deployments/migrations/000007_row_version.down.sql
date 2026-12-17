BEGIN;
DROP TRIGGER IF EXISTS trg_clause_deviation_rules_row_version ON clause_deviation_rules;
DROP TRIGGER IF EXISTS trg_contract_templates_row_version ON contract_templates;
DROP TRIGGER IF EXISTS trg_clauses_row_version ON clauses;
ALTER TABLE clause_deviation_rules DROP COLUMN IF EXISTS row_version;
ALTER TABLE contract_templates DROP COLUMN IF EXISTS row_version;
ALTER TABLE clauses DROP COLUMN IF EXISTS row_version;
DROP FUNCTION IF EXISTS bump_row_version();
COMMIT;
