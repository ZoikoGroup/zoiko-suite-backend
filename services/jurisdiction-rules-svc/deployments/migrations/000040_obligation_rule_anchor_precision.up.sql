-- 000040: the anchor precision of a schema-v2 obligation rule (rule resolution contract, CTO directive Q8).
--
-- ADDITIVE. A licence deadline resolution has to say whether the anchor is a DATE or a DATETIME, and nothing stored on a
-- v2 rule said so. It is stated by the author when the rule is drafted and is never defaulted: a v2 rule with no stored
-- precision (including every v2 rule drafted before this migration) resolves as NOT_CONFIGURED for that field. Legacy
-- (schema v1) rules never carry one.

ALTER TABLE obligation_rules ADD COLUMN IF NOT EXISTS anchor_precision VARCHAR(8);

ALTER TABLE obligation_rules DROP CONSTRAINT IF EXISTS ck_obligation_anchor_precision;
ALTER TABLE obligation_rules
    ADD CONSTRAINT ck_obligation_anchor_precision CHECK (
        anchor_precision IS NULL OR (schema_version = 2 AND anchor_precision IN ('DATE', 'DATETIME')));

-- Like the spec, the precision is part of the rule's identity: not even a draft can have it rewritten in place.
CREATE OR REPLACE FUNCTION jur_obligation_guard() RETURNS trigger AS $$
BEGIN
    IF OLD.status = 'PUBLISHED' THEN
        RAISE EXCEPTION 'a published obligation rule is immutable; publish a new version' USING ERRCODE = '23514';
    END IF;
    IF NEW.obligation_rule_id <> OLD.obligation_rule_id OR NEW.jurisdiction_id <> OLD.jurisdiction_id OR NEW.obligation_code <> OLD.obligation_code
       OR NEW.rule_version <> OLD.rule_version OR NEW.created_at <> OLD.created_at OR NEW.created_by_principal_id <> OLD.created_by_principal_id THEN
        RAISE EXCEPTION 'obligation rule identity is immutable' USING ERRCODE = '23514';
    END IF;
    IF NEW.schema_version <> OLD.schema_version OR NEW.deadline_spec IS DISTINCT FROM OLD.deadline_spec
       OR NEW.anchor_precision IS DISTINCT FROM OLD.anchor_precision THEN
        RAISE EXCEPTION 'the schema version, deadline spec and anchor precision of an obligation rule are immutable; draft a new version' USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'PUBLISHED' AND NOT EXISTS (SELECT 1 FROM obligation_rule_sources WHERE obligation_rule_id = OLD.obligation_rule_id) THEN
        RAISE EXCEPTION 'an obligation rule cannot be published without a source' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
