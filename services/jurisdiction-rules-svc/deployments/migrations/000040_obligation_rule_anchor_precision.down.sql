-- 000040 down: remove the anchor precision. obligation_rules is append-only, so the column cannot be dropped silently:
-- the revert REFUSES while any rule states a precision (that statement would be lost).
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM obligation_rules WHERE anchor_precision IS NOT NULL) THEN
        RAISE EXCEPTION '000040 down refused: obligation rules state an anchor precision that would be lost';
    END IF;
END $$;
ALTER TABLE obligation_rules DROP CONSTRAINT IF EXISTS ck_obligation_anchor_precision;
ALTER TABLE obligation_rules DROP COLUMN IF EXISTS anchor_precision;

-- Restore the 000039 guard.
CREATE OR REPLACE FUNCTION jur_obligation_guard() RETURNS trigger AS $$
BEGIN
    IF OLD.status = 'PUBLISHED' THEN
        RAISE EXCEPTION 'a published obligation rule is immutable; publish a new version' USING ERRCODE = '23514';
    END IF;
    IF NEW.obligation_rule_id <> OLD.obligation_rule_id OR NEW.jurisdiction_id <> OLD.jurisdiction_id OR NEW.obligation_code <> OLD.obligation_code
       OR NEW.rule_version <> OLD.rule_version OR NEW.created_at <> OLD.created_at OR NEW.created_by_principal_id <> OLD.created_by_principal_id THEN
        RAISE EXCEPTION 'obligation rule identity is immutable' USING ERRCODE = '23514';
    END IF;
    IF NEW.schema_version <> OLD.schema_version OR NEW.deadline_spec IS DISTINCT FROM OLD.deadline_spec THEN
        RAISE EXCEPTION 'the schema version and deadline spec of an obligation rule are immutable; draft a new version' USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'PUBLISHED' AND NOT EXISTS (SELECT 1 FROM obligation_rule_sources WHERE obligation_rule_id = OLD.obligation_rule_id) THEN
        RAISE EXCEPTION 'an obligation rule cannot be published without a source' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
