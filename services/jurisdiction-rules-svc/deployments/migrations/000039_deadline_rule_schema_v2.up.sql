-- 000039: deadline rule schema v2 (CTO directive Q7; docs/adr/ADR-0001).
--
-- ADDITIVE. Every existing obligation rule keeps schema_version 1 and its
-- exact columns, constraints and behaviour (AFTER is implied for v1 rules and
-- never stored). A v2 rule carries its explicit BEFORE/AFTER direction, a
-- non-negative magnitude and every other mandatory calculation field in one
-- JSONB document, deadline_spec, validated in the service and backstopped here.
-- The legacy columns of a v2 row hold neutral placeholders (zero offsets,
-- adjustment NONE) which the constraint enforces, so no legacy reader can
-- mistake a v2 row for a rule with a real offset.

ALTER TABLE obligation_rules
    ADD COLUMN IF NOT EXISTS schema_version SMALLINT NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS deadline_spec  JSONB;

ALTER TABLE obligation_rules DROP CONSTRAINT IF EXISTS ck_obligation_schema_version;
ALTER TABLE obligation_rules
    ADD CONSTRAINT ck_obligation_schema_version CHECK (schema_version IN (1, 2));

ALTER TABLE obligation_rules DROP CONSTRAINT IF EXISTS ck_obligation_deadline_spec;
ALTER TABLE obligation_rules
    ADD CONSTRAINT ck_obligation_deadline_spec CHECK (
        (schema_version = 1 AND deadline_spec IS NULL)
        OR (schema_version = 2
            AND deadline_spec IS NOT NULL
            AND jsonb_typeof(deadline_spec) = 'object'
            AND deadline_spec->>'direction' IN ('BEFORE', 'AFTER')
            AND (deadline_spec->>'magnitude') ~ '^[0-9]+$'
            AND deadline_spec->>'unit' IN ('CALENDAR_DAY', 'BUSINESS_DAY', 'MONTH', 'YEAR')
            AND deadline_spec ? 'anchor_kind' AND deadline_spec ? 'inclusion' AND deadline_spec ? 'month_end_behaviour'
            AND deadline_spec ? 'calendar_id' AND deadline_spec ? 'calendar_version' AND deadline_spec ? 'adjustment_direction'
            AND deadline_spec ? 'timezone' AND deadline_spec ? 'cutoff_time'
            AND offset_months = 0 AND offset_days = 0 AND NOT offset_to_month_end
            AND business_day_adjustment = 'NONE' AND NOT cutoff_applies AND NOT extension_allowed));

-- The schema version and the spec are part of the rule's identity: not even a
-- draft can be moved between formats or have its offset rewritten in place.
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
