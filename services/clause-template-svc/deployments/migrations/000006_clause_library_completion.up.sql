-- LEG-06 completion: what the audit of the spec (§8) found missing.
--
--   body_hash          sha256 of the clause text, kept by trigger so it can never disagree with the text. Evidence
--                      for "clause text hash" and what a contract's link is compared against.
--   family_id          versions of one clause. A new version of an approved clause is a new row (approved text is not
--                      edited in place) that supersedes the old one; the family ties them together for as-of reads.
--   superseded_at      when it stopped being the clause in force.
--   language, risk_classification, policy_tags, contract_types, approval_owner
--                      the applicability and playbook metadata the spec lists as required inputs. All optional and
--                      never defaulted: an absent value means nobody stated it.
--   human_review_*     who confirmed, as a human, the review of AI-authored text. AI-authored language cannot be
--                      approved or activated without it.
--   clause_versions.actor_id   who caused each snapshot (created_by only ever held the clause's author).
--   deviation rules    a fallback position and the approval a deviation needs, plus reject and retire.
BEGIN;

ALTER TABLE clauses ADD COLUMN IF NOT EXISTS body_hash TEXT;
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS family_id TEXT;
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS supersedes_clause_id TEXT;
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS superseded_at TIMESTAMPTZ;
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS language TEXT;
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS risk_classification TEXT;
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS policy_tags TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS contract_types TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS approval_owner TEXT;
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS human_review_confirmed_by TEXT;
ALTER TABLE clauses ADD COLUMN IF NOT EXISTS human_review_confirmed_at TIMESTAMPTZ;
ALTER TABLE clauses DROP CONSTRAINT IF EXISTS ck_clause_risk;
ALTER TABLE clauses ADD CONSTRAINT ck_clause_risk
    CHECK (risk_classification IS NULL OR risk_classification IN ('LOW','MEDIUM','HIGH','CRITICAL'));

ALTER TABLE clause_versions ADD COLUMN IF NOT EXISTS actor_id TEXT;
ALTER TABLE clause_versions ADD COLUMN IF NOT EXISTS body_hash TEXT;

CREATE OR REPLACE FUNCTION clause_body_hash() RETURNS trigger AS $$
BEGIN
    NEW.body_hash := encode(sha256(convert_to(NEW.body, 'UTF8')), 'hex');
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_clauses_body_hash ON clauses;
CREATE TRIGGER trg_clauses_body_hash BEFORE INSERT OR UPDATE OF body ON clauses
    FOR EACH ROW EXECUTE FUNCTION clause_body_hash();
DROP TRIGGER IF EXISTS trg_clause_versions_body_hash ON clause_versions;
CREATE TRIGGER trg_clause_versions_body_hash BEFORE INSERT OR UPDATE OF body ON clause_versions
    FOR EACH ROW EXECUTE FUNCTION clause_body_hash();

-- Rows written before this migration: the hash is a pure function of text that is already there.
UPDATE clauses SET body = body WHERE body_hash IS NULL;
UPDATE clause_versions SET body = body WHERE body_hash IS NULL;

CREATE INDEX IF NOT EXISTS idx_clauses_family ON clauses (tenant_id, COALESCE(family_id, clause_id));
CREATE INDEX IF NOT EXISTS idx_clauses_find ON clauses (tenant_id, category, jurisdiction_id, status);

-- ---- deviation rules ----
ALTER TABLE clause_deviation_rules ADD COLUMN IF NOT EXISTS fallback_text TEXT;
ALTER TABLE clause_deviation_rules ADD COLUMN IF NOT EXISTS approval_requirement TEXT;
ALTER TABLE clause_deviation_rules ADD COLUMN IF NOT EXISTS decided_by TEXT;
ALTER TABLE clause_deviation_rules ADD COLUMN IF NOT EXISTS decided_at TIMESTAMPTZ;
ALTER TABLE clause_deviation_rules ADD COLUMN IF NOT EXISTS decision_note TEXT;
ALTER TABLE clause_deviation_rules ADD COLUMN IF NOT EXISTS retired_by TEXT;
ALTER TABLE clause_deviation_rules ADD COLUMN IF NOT EXISTS retired_at TIMESTAMPTZ;
ALTER TABLE clause_deviation_rules DROP CONSTRAINT IF EXISTS clause_deviation_rules_status_known;
ALTER TABLE clause_deviation_rules ADD CONSTRAINT clause_deviation_rules_status_known
    CHECK (status IN ('PROPOSED','APPROVED','REJECTED','RETIRED'));

-- ---- templates ----
ALTER TABLE contract_templates ADD COLUMN IF NOT EXISTS archived_by TEXT;
ALTER TABLE contract_templates ADD COLUMN IF NOT EXISTS archived_at TIMESTAMPTZ;

COMMIT;
