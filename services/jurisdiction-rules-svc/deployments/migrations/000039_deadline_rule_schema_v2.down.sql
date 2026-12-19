-- 000039 down: remove deadline rule schema v2. obligation_rules is append-only
-- (rows cannot be deleted), so the revert REFUSES while any v2 rule exists:
-- a v1-only schema cannot represent it. Export the v2 rules and retire them
-- (supersede in a pack, then restore from backup to a pre-000039 snapshot)
-- before reverting; with none present the revert is a clean drop.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM obligation_rules WHERE schema_version = 2) THEN
        RAISE EXCEPTION '000039 down refused: schema-v2 obligation rules exist and cannot be deleted (append-only)';
    END IF;
END $$;
ALTER TABLE obligation_rules DROP CONSTRAINT IF EXISTS ck_obligation_deadline_spec;
ALTER TABLE obligation_rules DROP CONSTRAINT IF EXISTS ck_obligation_schema_version;
ALTER TABLE obligation_rules DROP COLUMN IF EXISTS deadline_spec;
ALTER TABLE obligation_rules DROP COLUMN IF EXISTS schema_version;

-- Restore the 000010 guard.
CREATE OR REPLACE FUNCTION jur_obligation_guard() RETURNS trigger AS $$
BEGIN
    IF OLD.status = 'PUBLISHED' THEN
        RAISE EXCEPTION 'a published obligation rule is immutable; publish a new version' USING ERRCODE = '23514';
    END IF;
    IF NEW.obligation_rule_id <> OLD.obligation_rule_id OR NEW.jurisdiction_id <> OLD.jurisdiction_id OR NEW.obligation_code <> OLD.obligation_code
       OR NEW.rule_version <> OLD.rule_version OR NEW.created_at <> OLD.created_at OR NEW.created_by_principal_id <> OLD.created_by_principal_id THEN
        RAISE EXCEPTION 'obligation rule identity is immutable' USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'PUBLISHED' AND NOT EXISTS (SELECT 1 FROM obligation_rule_sources WHERE obligation_rule_id = OLD.obligation_rule_id) THEN
        RAISE EXCEPTION 'an obligation rule cannot be published without a source' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
