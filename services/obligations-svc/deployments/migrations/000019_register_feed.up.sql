-- 000019: register feed into the corporate obligation calendar (LEG-12).
--
-- Permit, IP and officer register events are not deadlines. They become
-- obligations only through a RULE the content owners configure here AND a
-- jurisdiction rule that jurisdiction-rules-svc certifies. Nothing in this
-- migration seeds either: both tables start empty, and an event with no rule or
-- no certified jurisdiction rule leaves a visible, queryable outcome row
-- (never a due date).
--
--   register_feed_rules     which register event type, in which jurisdiction, asks which
--                           jurisdiction obligation code, from which date in the event, raising
--                           which catalogue definition. Append-only except retirement.
--   register_feed_intake    one row per (source event, rule): the outcome of asking.
--                           CLOCK_STARTED carries the obligation and clock; every other outcome
--                           is a gap the calendar shows. Re-evaluation updates the row and
--                           appends the attempt.
--   register_feed_attempts  append-only log of every evaluation attempt.

BEGIN;

CREATE TABLE register_feed_rules (
    rule_id                UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id              UUID        NOT NULL,
    source_service         TEXT        NOT NULL CHECK (btrim(source_service) <> ''),
    event_type             TEXT        NOT NULL CHECK (btrim(event_type) <> ''),
    -- '*' = any jurisdiction the event names.
    jurisdiction_code      TEXT        NOT NULL DEFAULT '*' CHECK (btrim(jurisdiction_code) <> ''),
    -- Where in the event JSON the jurisdiction is, when the envelope has none (dotted path).
    jurisdiction_path      TEXT,
    -- Where in the event JSON the date the rule counts from is (dotted path, a YYYY-MM-DD or RFC 3339 value).
    anchor_path            TEXT        NOT NULL CHECK (btrim(anchor_path) <> ''),
    -- Which fact of the jurisdiction calculation that date is.
    anchor_kind            TEXT        NOT NULL CHECK (anchor_kind IN ('EVENT_DATE', 'REGISTRATION_DATE', 'ANNIVERSARY_DATE', 'PERIOD_END')),
    rule_obligation_code   TEXT        NOT NULL CHECK (btrim(rule_obligation_code) <> ''),
    obligation_definition_id UUID      NOT NULL,
    clock_class            TEXT        NOT NULL CHECK (clock_class IN ('HARD_LEGAL', 'REGULATORY', 'CONTRACTUAL', 'INTERNAL_SLA', 'ADVISORY')),
    due_soon_days          INT         CHECK (due_soon_days IS NULL OR due_soon_days BETWEEN 0 AND 366),
    reason                 TEXT        NOT NULL CHECK (btrim(reason) <> ''),
    created_by             TEXT        NOT NULL,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    retired_at             TIMESTAMPTZ,
    retired_by             TEXT,
    retire_reason          TEXT,
    CHECK ((retired_at IS NULL AND retired_by IS NULL AND retire_reason IS NULL)
        OR (retired_at IS NOT NULL AND retired_by IS NOT NULL AND btrim(coalesce(retire_reason, '')) <> ''))
);
CREATE INDEX idx_register_feed_rules_match ON register_feed_rules (tenant_id, event_type) WHERE retired_at IS NULL;

CREATE OR REPLACE FUNCTION register_feed_rules_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'register_feed_rules: rows are never deleted; retire the rule' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.retired_at IS NOT NULL THEN
        RAISE EXCEPTION 'register_feed_rules: a retired rule is final' USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.rule_id, NEW.tenant_id, NEW.source_service, NEW.event_type, NEW.jurisdiction_code, NEW.jurisdiction_path,
        NEW.anchor_path, NEW.anchor_kind, NEW.rule_obligation_code, NEW.obligation_definition_id, NEW.clock_class,
        NEW.due_soon_days, NEW.reason, NEW.created_by, NEW.created_at)
       IS DISTINCT FROM
       (OLD.rule_id, OLD.tenant_id, OLD.source_service, OLD.event_type, OLD.jurisdiction_code, OLD.jurisdiction_path,
        OLD.anchor_path, OLD.anchor_kind, OLD.rule_obligation_code, OLD.obligation_definition_id, OLD.clock_class,
        OLD.due_soon_days, OLD.reason, OLD.created_by, OLD.created_at) THEN
        RAISE EXCEPTION 'register_feed_rules: only retirement may change a rule; add a new rule instead' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER register_feed_rules_guard BEFORE UPDATE OR DELETE ON register_feed_rules
    FOR EACH ROW EXECUTE FUNCTION register_feed_rules_guard();

CREATE TABLE register_feed_intake (
    intake_id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id          UUID        NOT NULL,
    source_event_id    TEXT        NOT NULL CHECK (btrim(source_event_id) <> ''),
    source_service     TEXT        NOT NULL,
    event_type         TEXT        NOT NULL,
    source_object_type TEXT        NOT NULL,
    source_object_id   TEXT        NOT NULL,
    legal_entity_id    UUID,
    jurisdiction_code  TEXT,
    rule_id            UUID        REFERENCES register_feed_rules (rule_id),
    anchor_date        DATE,
    event_basis        TEXT,
    outcome            TEXT        NOT NULL CHECK (outcome IN (
        'CLOCK_STARTED', 'NO_MAPPING', 'NO_JURISDICTION', 'NO_ANCHOR', 'BASIS_NOT_AUTHORITATIVE',
        'NO_RULE', 'RULE_NOT_CERTIFIED', 'CALCULATION_REFUSED', 'EVALUATION_REFUSED', 'SUPERSEDED')),
    detail             JSONB       NOT NULL DEFAULT '{}'::jsonb,
    -- The source event as received: a gap is re-evaluated against it when content or a rule arrives later.
    event              JSONB       NOT NULL,
    event_time         TIMESTAMPTZ NOT NULL,
    calculation_outcome TEXT,
    decision_id        TEXT,
    obligation_id      UUID,
    clock_id           UUID,
    attempts           INT         NOT NULL DEFAULT 1,
    first_seen_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    evaluated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- A started clock names its obligation and clock; nothing else may.
    CHECK ((outcome = 'CLOCK_STARTED') = (clock_id IS NOT NULL AND obligation_id IS NOT NULL))
);
-- One row per (event, rule); an event no rule matched has one row with no rule.
CREATE UNIQUE INDEX uq_register_feed_intake_event_rule ON register_feed_intake
    (tenant_id, source_event_id, COALESCE(rule_id, '00000000-0000-0000-0000-000000000000'::uuid));
CREATE INDEX idx_register_feed_intake_entity ON register_feed_intake (tenant_id, legal_entity_id, outcome, evaluated_at DESC);

CREATE OR REPLACE FUNCTION register_feed_intake_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'register_feed_intake: rows are never deleted' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.outcome IN ('CLOCK_STARTED', 'SUPERSEDED') THEN
        RAISE EXCEPTION 'register_feed_intake: a started or superseded row is final (supersede the clock instead)' USING ERRCODE = 'check_violation';
    END IF;
    IF (NEW.intake_id, NEW.tenant_id, NEW.source_event_id, NEW.source_service, NEW.event_type, NEW.source_object_type,
        NEW.source_object_id, NEW.rule_id, NEW.first_seen_at)
       IS DISTINCT FROM
       (OLD.intake_id, OLD.tenant_id, OLD.source_event_id, OLD.source_service, OLD.event_type, OLD.source_object_type,
        OLD.source_object_id, OLD.rule_id, OLD.first_seen_at) THEN
        RAISE EXCEPTION 'register_feed_intake: the source event of a row never changes' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER register_feed_intake_guard BEFORE UPDATE OR DELETE ON register_feed_intake
    FOR EACH ROW EXECUTE FUNCTION register_feed_intake_guard();

CREATE TABLE register_feed_attempts (
    attempt_id   UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    UUID        NOT NULL,
    intake_id    UUID        NOT NULL REFERENCES register_feed_intake (intake_id),
    outcome      TEXT        NOT NULL,
    calculation_outcome TEXT,
    detail       JSONB       NOT NULL DEFAULT '{}'::jsonb,
    actor        TEXT        NOT NULL,
    attempted_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_register_feed_attempts_intake ON register_feed_attempts (intake_id, attempted_at);
CREATE TRIGGER register_feed_attempts_append_only BEFORE UPDATE OR DELETE ON register_feed_attempts
    FOR EACH ROW EXECUTE FUNCTION obligations_append_only();

ALTER TABLE register_feed_rules ENABLE ROW LEVEL SECURITY;
ALTER TABLE register_feed_rules FORCE ROW LEVEL SECURITY;
CREATE POLICY register_feed_rules_tenant ON register_feed_rules FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE register_feed_intake ENABLE ROW LEVEL SECURITY;
ALTER TABLE register_feed_intake FORCE ROW LEVEL SECURITY;
CREATE POLICY register_feed_intake_tenant ON register_feed_intake FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE register_feed_attempts ENABLE ROW LEVEL SECURITY;
ALTER TABLE register_feed_attempts FORCE ROW LEVEL SECURITY;
CREATE POLICY register_feed_attempts_tenant ON register_feed_attempts FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_obligations') THEN
        GRANT SELECT, INSERT, UPDATE ON register_feed_rules, register_feed_intake TO app_obligations;
        GRANT SELECT, INSERT ON register_feed_attempts TO app_obligations;
    END IF;
END $$;

COMMENT ON TABLE register_feed_rules IS 'LEG-12: which register events raise which jurisdiction obligation. Empty until content owners configure it (000019).';
COMMENT ON TABLE register_feed_intake IS 'LEG-12: outcome of each register event; every non-CLOCK_STARTED row is a visible gap (000019).';

COMMIT;
