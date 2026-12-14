-- Migration: 000025_matching_rules_and_automatic_identity.up.sql
--
-- BR-04a (tracker docs/architecture/phase3-financial-engine-tracker.md; SPEC_DEVIATIONS A3). ZS-CONTROL-001
-- invariant 4: "rules and tolerances are versioned and pinned to the run"; invariant 5: a tolerance never turns a
-- missing or unauthorized record into a valid one; "auto-match may resolve items; certification remains
-- attributable to the authorized owner". This migration is the governance and identity layer only. No matching
-- pass exists yet (BR-04b onward); nothing here decides that two records match.
--
-- matching_rule_sets            a named rule set of one legal entity. Never edited or deleted.
-- matching_rule_versions        its versions: a DRAFT until a principal other than the creator approves it, then
--                               immutable. The rules are JSON with a SHA-256 the service re-verifies on every load.
-- reconciliation_run_matching_pins
--                               the rules a run is governed by, sealed once: exact version and digest, the date they
--                               were resolved for and, when the rules reference one, the governed tolerance copied
--                               with its full provenance (policy id and version, metric, context, values, basis,
--                               effective date, approver, digest). One per run; append-only; only on a DRAFT run.
-- bank_match_groups             gains the identity of an automatic match: method AUTOMATIC, executed_by (the engine's
--                               service identity), and the run, rule version, digest, pass and confidence that
--                               produced it. proposed_by stays the human preparer; decided_by stays the human
--                               checker and is NULL only for a match the rules confirmed themselves.

BEGIN;

SET LOCAL lock_timeout = '10s';

-- ── rule sets ────────────────────────────────────────────────────────────────

CREATE TABLE matching_rule_sets (
    rule_set_id      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        UUID NOT NULL,
    legal_entity_id  UUID NOT NULL,
    name             VARCHAR(64) NOT NULL,
    created_by       VARCHAR(255) NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT matching_rule_sets_name CHECK (length(btrim(name)) > 0),
    CONSTRAINT uq_matching_rule_sets_name UNIQUE (tenant_id, legal_entity_id, name),
    CONSTRAINT uq_matching_rule_sets_scope UNIQUE (rule_set_id, tenant_id, legal_entity_id)
);

CREATE TABLE matching_rule_versions (
    rule_version_id  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        UUID NOT NULL,
    legal_entity_id  UUID NOT NULL,
    rule_set_id      UUID NOT NULL,
    version          BIGINT NOT NULL,
    rules            JSONB NOT NULL,
    rules_sha256     CHAR(64) NOT NULL,
    effective_from   DATE NOT NULL,
    reason           TEXT NOT NULL,
    created_by       VARCHAR(255) NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    approved_by      VARCHAR(255),
    approved_at      TIMESTAMPTZ,
    CONSTRAINT fk_matching_rule_versions_set FOREIGN KEY (rule_set_id, tenant_id, legal_entity_id)
        REFERENCES matching_rule_sets (rule_set_id, tenant_id, legal_entity_id),
    CONSTRAINT matching_rule_versions_version CHECK (version >= 1),
    CONSTRAINT matching_rule_versions_digest CHECK (rules_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT matching_rule_versions_reason CHECK (length(btrim(reason)) > 0),
    CONSTRAINT matching_rule_versions_rules_object CHECK (jsonb_typeof(rules) = 'object' AND jsonb_typeof(rules -> 'passes') = 'array'),
    CONSTRAINT matching_rule_versions_approval CHECK ((approved_by IS NULL) = (approved_at IS NULL)),
    -- Maker-checker: whoever wrote the rules cannot approve them.
    CONSTRAINT matching_rule_versions_maker_checker CHECK (approved_by IS NULL OR approved_by <> created_by),
    CONSTRAINT uq_matching_rule_versions_number UNIQUE (rule_set_id, version),
    CONSTRAINT uq_matching_rule_versions_pin_ref UNIQUE (rule_version_id, tenant_id, legal_entity_id, rule_set_id, version, rules_sha256)
);
CREATE INDEX idx_matching_rule_versions_effective ON matching_rule_versions (rule_set_id, effective_from DESC, version DESC)
    WHERE approved_by IS NOT NULL;

CREATE OR REPLACE FUNCTION guard_matching_rule_set() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'matching_rule_sets rows are append-only and can never be updated or deleted';
END $$;
CREATE TRIGGER trg_guard_matching_rule_set BEFORE UPDATE OR DELETE ON matching_rule_sets
    FOR EACH ROW EXECUTE FUNCTION guard_matching_rule_set();

-- A version is born a draft, may be approved exactly once (nothing else about it changes), and is never deleted.
CREATE OR REPLACE FUNCTION guard_matching_rule_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'matching_rule_versions rows are never deleted';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.approved_by IS NOT NULL THEN
            RAISE EXCEPTION 'a matching rule version is created as a draft and approved separately';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.approved_by IS NOT NULL THEN
        RAISE EXCEPTION 'an approved matching rule version is immutable';
    END IF;
    IF NEW.approved_by IS NULL THEN
        RAISE EXCEPTION 'a draft matching rule version can only be approved, not edited';
    END IF;
    IF (to_jsonb(NEW) - 'approved_by' - 'approved_at') IS DISTINCT FROM (to_jsonb(OLD) - 'approved_by' - 'approved_at') THEN
        RAISE EXCEPTION 'approving a matching rule version cannot change it';
    END IF;
    -- No back-dating: a version cannot be approved with an effective date earlier than one already approved for the set.
    IF EXISTS (SELECT 1 FROM matching_rule_versions v
               WHERE v.rule_set_id = NEW.rule_set_id AND v.approved_by IS NOT NULL
                 AND v.effective_from > NEW.effective_from) THEN
        RAISE EXCEPTION 'matching_rule_backdated: effective_from precedes an approved version of the rule set'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER trg_guard_matching_rule_version BEFORE INSERT OR UPDATE OR DELETE ON matching_rule_versions
    FOR EACH ROW EXECUTE FUNCTION guard_matching_rule_version();

-- ── the run's pin ────────────────────────────────────────────────────────────

-- The pin references a run by (run_id, tenant, entity): the run, the rule set and the pin cannot disagree about
-- tenant or legal entity.
ALTER TABLE reconciliation_runs ADD CONSTRAINT uq_reconciliation_runs_scope UNIQUE (run_id, tenant_id, legal_entity_id);

CREATE TABLE reconciliation_run_matching_pins (
    run_id            UUID PRIMARY KEY,
    tenant_id         UUID NOT NULL,
    legal_entity_id   UUID NOT NULL,
    rule_set_id       UUID NOT NULL,
    rule_version_id   UUID NOT NULL,
    rule_version      BIGINT NOT NULL,
    rules_sha256      CHAR(64) NOT NULL,
    resolution_date   DATE NOT NULL,
    pinned_by         VARCHAR(255) NOT NULL,
    pinned_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    correlation_id    VARCHAR(255),
    -- the governed tolerance, when the rules reference one (all or nothing)
    tol_policy_id            UUID,
    tol_policy_version       INT,
    tol_metric               VARCHAR(64),
    tol_context              VARCHAR(64),
    tol_absolute             VARCHAR(64),
    tol_percentage           VARCHAR(64),
    tol_percentage_base      VARCHAR(64),
    tol_date_days            INT,
    tol_date_basis           VARCHAR(16),
    tol_currency             VARCHAR(16),
    tol_permitted_contexts   TEXT[],
    tol_effective_from       DATE,
    tol_approved_by          VARCHAR(255),
    tol_approved_at          TIMESTAMPTZ,
    tol_resolved_as_of       DATE,
    tol_digest               CHAR(64),
    CONSTRAINT fk_pin_run FOREIGN KEY (run_id, tenant_id, legal_entity_id)
        REFERENCES reconciliation_runs (run_id, tenant_id, legal_entity_id),
    CONSTRAINT fk_pin_rule_version FOREIGN KEY (rule_version_id, tenant_id, legal_entity_id, rule_set_id, rule_version, rules_sha256)
        REFERENCES matching_rule_versions (rule_version_id, tenant_id, legal_entity_id, rule_set_id, version, rules_sha256),
    CONSTRAINT uq_pin_group_ref UNIQUE (run_id, rule_version_id, rules_sha256),
    CONSTRAINT pin_tolerance_all_or_nothing CHECK (
        (tol_policy_id IS NULL AND tol_policy_version IS NULL AND tol_metric IS NULL AND tol_context IS NULL
         AND tol_absolute IS NULL AND tol_percentage IS NULL AND tol_percentage_base IS NULL AND tol_date_days IS NULL
         AND tol_date_basis IS NULL AND tol_currency IS NULL AND tol_permitted_contexts IS NULL
         AND tol_effective_from IS NULL AND tol_approved_by IS NULL AND tol_approved_at IS NULL
         AND tol_resolved_as_of IS NULL AND tol_digest IS NULL)
        OR
        (tol_policy_id IS NOT NULL AND tol_policy_version IS NOT NULL AND tol_metric IS NOT NULL AND tol_context IS NOT NULL
         AND tol_absolute IS NOT NULL AND tol_percentage IS NOT NULL AND tol_percentage_base IS NOT NULL
         AND tol_date_days IS NOT NULL AND tol_date_basis IS NOT NULL AND tol_currency IS NOT NULL
         AND tol_permitted_contexts IS NOT NULL AND tol_effective_from IS NOT NULL AND tol_approved_by IS NOT NULL
         AND tol_approved_at IS NOT NULL AND tol_resolved_as_of IS NOT NULL AND tol_digest IS NOT NULL)),
    CONSTRAINT pin_tolerance_sane CHECK (
        tol_policy_id IS NULL OR (
            tol_digest ~ '^[0-9a-f]{64}$' AND tol_date_days >= 0 AND tol_date_basis = 'CALENDAR'
            AND tol_context = ANY (tol_permitted_contexts) AND tol_effective_from <= tol_resolved_as_of
            AND tol_resolved_as_of = resolution_date)),
    CONSTRAINT pin_digest CHECK (rules_sha256 ~ '^[0-9a-f]{64}$')
);

CREATE OR REPLACE FUNCTION guard_run_matching_pin() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    run_status      VARCHAR(32);
    run_superseded  UUID;
    v_approved_by   VARCHAR(255);
    v_effective     DATE;
    v_rules         JSONB;
    v_tol           JSONB;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'reconciliation_run_matching_pins rows are append-only and can never be updated or deleted';
    END IF;
    SELECT status, superseded_by_run_id INTO run_status, run_superseded FROM reconciliation_runs WHERE run_id = NEW.run_id;
    IF run_status IS DISTINCT FROM 'DRAFT' OR run_superseded IS NOT NULL THEN
        RAISE EXCEPTION 'matching rules can only be pinned to a DRAFT run (run is %)', run_status
            USING ERRCODE = 'check_violation';
    END IF;
    SELECT approved_by, effective_from, rules INTO v_approved_by, v_effective, v_rules
    FROM matching_rule_versions WHERE rule_version_id = NEW.rule_version_id;
    IF v_approved_by IS NULL THEN
        RAISE EXCEPTION 'an unapproved matching rule version cannot be pinned' USING ERRCODE = 'check_violation';
    END IF;
    IF v_effective > NEW.resolution_date THEN
        RAISE EXCEPTION 'a matching rule version cannot be pinned before its effective date' USING ERRCODE = 'check_violation';
    END IF;
    -- The pin carries a tolerance exactly when, and only as, the rules reference one.
    SELECT p -> 'tolerance' INTO v_tol FROM jsonb_array_elements(v_rules -> 'passes') p WHERE p ? 'tolerance' LIMIT 1;
    IF (v_tol IS NOT NULL) <> (NEW.tol_policy_id IS NOT NULL) THEN
        RAISE EXCEPTION 'the pin''s tolerance does not agree with the rules (references one: %, pinned: %)',
            v_tol IS NOT NULL, NEW.tol_policy_id IS NOT NULL USING ERRCODE = 'check_violation';
    END IF;
    IF v_tol IS NOT NULL AND ((v_tol ->> 'metric'), (v_tol ->> 'context'))
                             IS DISTINCT FROM (NEW.tol_metric, NEW.tol_context) THEN
        RAISE EXCEPTION 'the pinned tolerance metric or context differs from the one the rules reference'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER trg_guard_run_matching_pin BEFORE INSERT OR UPDATE OR DELETE ON reconciliation_run_matching_pins
    FOR EACH ROW EXECUTE FUNCTION guard_run_matching_pin();

-- Row-level security, as for every tenant table.
ALTER TABLE matching_rule_sets ENABLE ROW LEVEL SECURITY;
ALTER TABLE matching_rule_sets FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON matching_rule_sets FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);
ALTER TABLE matching_rule_versions ENABLE ROW LEVEL SECURITY;
ALTER TABLE matching_rule_versions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON matching_rule_versions FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);
ALTER TABLE reconciliation_run_matching_pins ENABLE ROW LEVEL SECURITY;
ALTER TABLE reconciliation_run_matching_pins FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON reconciliation_run_matching_pins FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

-- ── the identity of an automatic match ───────────────────────────────────────

ALTER TABLE bank_match_groups
    ADD COLUMN executed_by_principal_id VARCHAR(255),
    ADD COLUMN run_id                   UUID,
    ADD COLUMN rule_version_id          UUID,
    ADD COLUMN rules_sha256             CHAR(64),
    ADD COLUMN pass_id                  VARCHAR(32),
    ADD COLUMN confidence               VARCHAR(32);

ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_method;
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_method
    CHECK (method IN ('DIRECT', 'MAKER_CHECKER', 'LEGACY', 'AUTOMATIC'));

-- An automatic match carries its executing identity and the rules that made it, and only an automatic match does:
-- a manual caller cannot mark a group AUTOMATIC, nor attach provenance, by any route.
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_automatic_identity CHECK (
    (method = 'AUTOMATIC') = (executed_by_principal_id IS NOT NULL)
    AND (method = 'AUTOMATIC') = (run_id IS NOT NULL AND rule_version_id IS NOT NULL AND rules_sha256 IS NOT NULL
                                  AND pass_id IS NOT NULL AND confidence IS NOT NULL)
    AND (method = 'AUTOMATIC' OR (run_id IS NULL AND rule_version_id IS NULL AND rules_sha256 IS NULL
                                  AND pass_id IS NULL AND confidence IS NULL)));
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_executor_not_blank CHECK (
    executed_by_principal_id IS NULL OR length(btrim(executed_by_principal_id)) > 0);
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_confidence CHECK (
    confidence IS NULL OR confidence IN ('EXACT_KEY', 'EXACT_AMOUNT_DATE', 'WITHIN_TOLERANCE'));
-- The run's pin must exist and name this exact rule version and digest.
ALTER TABLE bank_match_groups ADD CONSTRAINT fk_bank_match_groups_pin FOREIGN KEY (run_id, rule_version_id, rules_sha256)
    REFERENCES reconciliation_run_matching_pins (run_id, rule_version_id, rules_sha256);

-- A decision needs a human checker, except that a match the rules confirmed themselves (AUTOMATIC) has none.
ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_decision;
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_decision CHECK (
    (status = 'PROPOSED') = (decided_at IS NULL)
    AND (status = 'PROPOSED' OR decided_by_principal_id IS NOT NULL OR (method = 'AUTOMATIC' AND status IN ('CONFIRMED', 'REVERSED')))
    AND (status <> 'PROPOSED' OR decided_by_principal_id IS NULL));

-- Maker-checker, extended: a human checker is never the preparer, and never the engine.
ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_maker_checker;
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_maker_checker CHECK (
    status = 'PROPOSED' OR (
        (method NOT IN ('MAKER_CHECKER', 'AUTOMATIC') OR decided_by_principal_id IS NULL OR decided_by_principal_id <> proposed_by_principal_id)
        AND (decided_by_principal_id IS NULL OR decided_by_principal_id IS DISTINCT FROM executed_by_principal_id)));

CREATE OR REPLACE FUNCTION guard_bank_match_group() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'bank_match_groups are never deleted; reject or reverse them';
    END IF;
    IF (NEW.match_group_id, NEW.tenant_id, NEW.legal_entity_id, NEW.bank_account_id, NEW.method, NEW.book_ref_type,
        NEW.currency, NEW.bank_total, NEW.book_total, NEW.difference, NEW.proposed_by_principal_id, NEW.proposed_at,
        NEW.source, NEW.legacy_issue, NEW.correlation_id, NEW.created_at,
        NEW.executed_by_principal_id, NEW.run_id, NEW.rule_version_id, NEW.rules_sha256, NEW.pass_id, NEW.confidence)
       IS DISTINCT FROM
       (OLD.match_group_id, OLD.tenant_id, OLD.legal_entity_id, OLD.bank_account_id, OLD.method, OLD.book_ref_type,
        OLD.currency, OLD.bank_total, OLD.book_total, OLD.difference, OLD.proposed_by_principal_id, OLD.proposed_at,
        OLD.source, OLD.legacy_issue, OLD.correlation_id, OLD.created_at,
        OLD.executed_by_principal_id, OLD.run_id, OLD.rule_version_id, OLD.rules_sha256, OLD.pass_id, OLD.confidence) THEN
        RAISE EXCEPTION 'bank_match_groups facts are immutable';
    END IF;
    IF NOT ((OLD.status = 'PROPOSED' AND NEW.status IN ('CONFIRMED', 'REJECTED'))
            OR (OLD.status = 'CONFIRMED' AND NEW.status = 'REVERSED')) THEN
        RAISE EXCEPTION 'bank_match_groups status % -> % is not allowed', OLD.status, NEW.status;
    END IF;
    IF OLD.status = 'CONFIRMED' AND (NEW.decided_by_principal_id, NEW.decided_at, NEW.decision_reason)
        IS DISTINCT FROM (OLD.decided_by_principal_id, OLD.decided_at, OLD.decision_reason) THEN
        RAISE EXCEPTION 'a confirmed match''s decision is immutable';
    END IF;
    RETURN NEW;
END $$;

-- An automatic match is made only on a run that can still change: never a certified or superseded one.
CREATE OR REPLACE FUNCTION guard_automatic_match_run() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    run_status     VARCHAR(32);
    run_entity     UUID;
    run_superseded UUID;
BEGIN
    SELECT status, legal_entity_id, superseded_by_run_id INTO run_status, run_entity, run_superseded
    FROM reconciliation_runs WHERE run_id = NEW.run_id;
    IF run_status IN ('CERTIFIED', 'SUPERSEDED', 'FAILED', 'DRAFT') OR run_superseded IS NOT NULL THEN
        RAISE EXCEPTION 'an automatic match cannot be recorded on a % run', run_status USING ERRCODE = 'check_violation';
    END IF;
    IF run_entity IS DISTINCT FROM NEW.legal_entity_id THEN
        RAISE EXCEPTION 'an automatic match must be in the legal entity of its run' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER trg_guard_automatic_match_run BEFORE INSERT ON bank_match_groups
    FOR EACH ROW WHEN (NEW.method = 'AUTOMATIC') EXECUTE FUNCTION guard_automatic_match_run();

COMMIT;
