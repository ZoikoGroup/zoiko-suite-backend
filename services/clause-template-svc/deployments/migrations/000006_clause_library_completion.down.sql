BEGIN;
ALTER TABLE contract_templates DROP COLUMN IF EXISTS archived_at;
ALTER TABLE contract_templates DROP COLUMN IF EXISTS archived_by;

-- Rows moved to RETIRED cannot go back to a vocabulary without it.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM clause_deviation_rules WHERE status = 'RETIRED') THEN
        RAISE EXCEPTION 'deviation rules are RETIRED; 000005 has no such status and the rows cannot be rewritten';
    END IF;
END $$;
ALTER TABLE clause_deviation_rules DROP CONSTRAINT IF EXISTS clause_deviation_rules_status_known;
ALTER TABLE clause_deviation_rules ADD CONSTRAINT clause_deviation_rules_status_known
    CHECK (status IN ('PROPOSED','APPROVED','REJECTED'));
ALTER TABLE clause_deviation_rules DROP COLUMN IF EXISTS retired_at;
ALTER TABLE clause_deviation_rules DROP COLUMN IF EXISTS retired_by;
ALTER TABLE clause_deviation_rules DROP COLUMN IF EXISTS decision_note;
ALTER TABLE clause_deviation_rules DROP COLUMN IF EXISTS decided_at;
ALTER TABLE clause_deviation_rules DROP COLUMN IF EXISTS decided_by;
ALTER TABLE clause_deviation_rules DROP COLUMN IF EXISTS approval_requirement;
ALTER TABLE clause_deviation_rules DROP COLUMN IF EXISTS fallback_text;

DROP INDEX IF EXISTS idx_clauses_find;
DROP INDEX IF EXISTS idx_clauses_family;
DROP TRIGGER IF EXISTS trg_clause_versions_body_hash ON clause_versions;
DROP TRIGGER IF EXISTS trg_clauses_body_hash ON clauses;
DROP FUNCTION IF EXISTS clause_body_hash();
ALTER TABLE clause_versions DROP COLUMN IF EXISTS body_hash;
ALTER TABLE clause_versions DROP COLUMN IF EXISTS actor_id;
ALTER TABLE clauses DROP CONSTRAINT IF EXISTS ck_clause_risk;
ALTER TABLE clauses DROP COLUMN IF EXISTS human_review_confirmed_at;
ALTER TABLE clauses DROP COLUMN IF EXISTS human_review_confirmed_by;
ALTER TABLE clauses DROP COLUMN IF EXISTS approval_owner;
ALTER TABLE clauses DROP COLUMN IF EXISTS contract_types;
ALTER TABLE clauses DROP COLUMN IF EXISTS policy_tags;
ALTER TABLE clauses DROP COLUMN IF EXISTS risk_classification;
ALTER TABLE clauses DROP COLUMN IF EXISTS language;
ALTER TABLE clauses DROP COLUMN IF EXISTS superseded_at;
ALTER TABLE clauses DROP COLUMN IF EXISTS supersedes_clause_id;
ALTER TABLE clauses DROP COLUMN IF EXISTS family_id;
ALTER TABLE clauses DROP COLUMN IF EXISTS body_hash;
COMMIT;
