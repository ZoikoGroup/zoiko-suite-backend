-- 000020: licence evaluations as an obligation / clock source (LEG-12).
--
-- jurisdiction-rules-svc answers POST /v1/licences:evaluate with a licence's validity window (valid_until,
-- renewal_window_opens, grace_ends_on) derived from a released, signed LICENCE_TYPE rule. obligations-svc never
-- derives those dates itself. This table records each answer verbatim, with the provenance jurisdiction-rules-svc
-- returned (decision, pack, rule, content digest), so a renewal deadline can be traced to the rule that made it.
--
-- Negative offsets: a renewal window opens BEFORE expiry. The obligation rule calculation cannot express that
-- (offsets there are 0..400 days forward), so the licence answer carries it: renewal_offset_days is
-- renewal_window_opens minus valid_until (<= 0) and grace_offset_days is grace_ends_on minus valid_until (>= 0).
-- They are derived from the upstream dates, never configured here, and are the offsets a clock milestone uses.
--
-- Rows are append-only. Nothing is seeded: the table is empty until a caller asks. A refusal or NO_RULE answer is
-- recorded too (outcome <> LICENCE_EVALUATED, no dates) so the gap stays visible instead of vanishing.

BEGIN;

CREATE TABLE licence_evaluations (
    evaluation_id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id             UUID        NOT NULL,
    legal_entity_id       UUID        NOT NULL,
    obligation_id         UUID        REFERENCES obligations (obligation_id),
    jurisdiction_code     TEXT        NOT NULL CHECK (btrim(jurisdiction_code) <> ''),
    licence_code          TEXT        NOT NULL CHECK (btrim(licence_code) <> ''),
    issue_date            DATE        NOT NULL,
    stated_expiry_date    DATE,
    as_of                 DATE        NOT NULL,
    -- What jurisdiction-rules-svc answered. LICENCE_EVALUATED is the only outcome that carries dates.
    outcome               TEXT        NOT NULL CHECK (btrim(outcome) <> ''),
    licence_status        TEXT        CHECK (licence_status IN ('NOT_YET_VALID', 'ACTIVE', 'RENEWAL_WINDOW', 'IN_GRACE', 'EXPIRED')),
    valid_until           DATE,
    renewal_window_opens  DATE,
    grace_ends_on         DATE,
    days_to_expiry        INT,
    renewal_offset_days   INT         CHECK (renewal_offset_days IS NULL OR renewal_offset_days <= 0),
    grace_offset_days     INT         CHECK (grace_offset_days IS NULL OR grace_offset_days >= 0),
    evidence_required     JSONB       NOT NULL DEFAULT '[]'::jsonb,
    explanation           JSONB       NOT NULL DEFAULT '[]'::jsonb,
    -- Provenance (R-INV-16): the upstream decision record, pack and rule.
    decision_id           TEXT,
    pack_ref              TEXT,
    pack_version          TEXT,
    pack_version_id       TEXT,
    rule_id               TEXT,
    rule_content_digest   TEXT,
    upstream_response     JSONB       NOT NULL,
    request               JSONB       NOT NULL,
    idempotency_key       TEXT        NOT NULL CHECK (btrim(idempotency_key) <> ''),
    request_hash          TEXT        NOT NULL,
    correlation_id        TEXT,
    created_by            TEXT        NOT NULL,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((outcome = 'LICENCE_EVALUATED') = (licence_status IS NOT NULL AND valid_until IS NOT NULL AND decision_id IS NOT NULL))
);
CREATE UNIQUE INDEX uq_licence_evaluations_key ON licence_evaluations (tenant_id, idempotency_key);
CREATE INDEX idx_licence_evaluations_entity ON licence_evaluations (tenant_id, legal_entity_id, valid_until, evaluation_id);

CREATE TRIGGER licence_evaluations_append_only BEFORE UPDATE OR DELETE ON licence_evaluations
    FOR EACH ROW EXECUTE FUNCTION obligations_append_only();

ALTER TABLE licence_evaluations ENABLE ROW LEVEL SECURITY;
ALTER TABLE licence_evaluations FORCE ROW LEVEL SECURITY;
CREATE POLICY licence_evaluations_tenant ON licence_evaluations FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_obligations') THEN
        GRANT SELECT, INSERT ON licence_evaluations TO app_obligations;
    END IF;
END $$;

COMMENT ON TABLE licence_evaluations IS 'LEG-12: recorded jurisdiction-rules-svc licences:evaluate answers with provenance and the negative renewal offset (000020).';

COMMIT;
