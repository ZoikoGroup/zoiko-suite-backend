-- 000021: certified licence / permit deadline evaluations (LEG-12, CTO directive Q8/Q9).
--
-- A deadline for a licence or permit is certified only from authoritative LEG-10 permit facts, a governed applicability
-- decision, a certified rule resolution from the rule pack and the REF-10 calendar it names. Nothing a tenant sends can
-- supply those. When an input is missing, provisional or ambiguous the row is NOT_CONFIGURED / NOT_CHECKED / BLOCKED, it
-- carries an assigned action and NO due instant.
--
-- Rows are append-only. A permit's evaluations form one chain per (tenant, permit): `sequence` is the version a caller
-- sends back as expected_version, and a successor (created on a permit status/expiry correction or a rule version
-- change) links to its predecessor, which stays untouched. Nothing is seeded.
--
-- Evaluations recorded in licence_evaluations (000020) are kept as they are and read back as LEGACY_UNVERIFIED: they
-- recorded an upstream licence window verbatim and never certified a clock.

BEGIN;

CREATE TABLE licence_deadline_evaluations (
    evaluation_id             UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id                 UUID        NOT NULL,
    legal_entity_id           UUID        NOT NULL,
    permit_id                 UUID        NOT NULL,
    permit_version            INT,
    permit_status             TEXT,
    permit_expiry_date        DATE,
    jurisdiction_code         TEXT,
    applicability_decision_id UUID,
    sequence                  INT         NOT NULL CHECK (sequence >= 1),
    predecessor_evaluation_id UUID        REFERENCES licence_deadline_evaluations (evaluation_id),
    change_reasons            JSONB       NOT NULL DEFAULT '[]'::jsonb,
    note                      TEXT        NOT NULL DEFAULT '',
    result                    TEXT        NOT NULL CHECK (result IN ('CERTIFIED', 'NOT_CONFIGURED', 'NOT_CHECKED', 'BLOCKED')),
    reasons                   JSONB       NOT NULL DEFAULT '[]'::jsonb,
    action_required           JSONB,
    -- the certified rule resolution, verbatim, and the members the certification check needs as columns
    resolution                JSONB,
    resolution_hash           TEXT,
    rule_id                   TEXT,
    rule_version              TEXT,
    rule_hash                 TEXT,
    pack_ref                  TEXT,
    pack_version              TEXT,
    regime                    TEXT,
    anchor_date               DATE,
    anchor_source             TEXT,
    anchor_precision          TEXT,
    direction                 TEXT        CHECK (direction IN ('BEFORE', 'AFTER')),
    magnitude                 INT         CHECK (magnitude IS NULL OR magnitude >= 0),
    unit                      TEXT        CHECK (unit IN ('DAYS', 'WEEKS', 'MONTHS', 'YEARS')),
    calendar_code             TEXT,
    calendar_version          INT,
    timezone                  TEXT,
    cutoff_time               TEXT,
    effective_date            DATE,
    source_citation           TEXT,
    approver                  TEXT,
    -- the calculation: base date, adjustments, final due instant, receipt
    base_date                 DATE,
    adjustments               JSONB       NOT NULL DEFAULT '[]'::jsonb,
    due_instant               TIMESTAMPTZ,
    calculation_receipt       JSONB,
    receipt_hash              TEXT,
    content_hash              TEXT        NOT NULL,
    as_of                     TIMESTAMPTZ NOT NULL,
    request                   JSONB       NOT NULL,
    idempotency_key           TEXT        NOT NULL CHECK (btrim(idempotency_key) <> ''),
    request_hash              TEXT        NOT NULL,
    correlation_id            TEXT,
    created_by                TEXT        NOT NULL,
    created_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- a row is certified exactly when it holds the whole certified resolution and the calculation made from it
    CHECK ((result = 'CERTIFIED') = (due_instant IS NOT NULL)),
    CHECK (result <> 'CERTIFIED' OR (
        permit_version IS NOT NULL AND permit_expiry_date IS NOT NULL AND jurisdiction_code IS NOT NULL AND applicability_decision_id IS NOT NULL
        AND rule_id IS NOT NULL AND rule_version IS NOT NULL AND rule_hash IS NOT NULL AND pack_ref IS NOT NULL AND pack_version IS NOT NULL
        AND regime IS NOT NULL AND anchor_date IS NOT NULL AND anchor_source IS NOT NULL AND anchor_precision IS NOT NULL
        AND direction IS NOT NULL AND magnitude IS NOT NULL AND unit IS NOT NULL AND calendar_code IS NOT NULL AND calendar_version IS NOT NULL
        AND timezone IS NOT NULL AND cutoff_time IS NOT NULL AND effective_date IS NOT NULL AND source_citation IS NOT NULL AND approver IS NOT NULL
        AND base_date IS NOT NULL AND calculation_receipt IS NOT NULL AND receipt_hash IS NOT NULL AND resolution_hash IS NOT NULL)),
    -- an uncertified row never carries a clock, and always names why and what to do
    CHECK (result = 'CERTIFIED' OR (due_instant IS NULL AND base_date IS NULL AND calculation_receipt IS NULL AND action_required IS NOT NULL
        AND jsonb_array_length(reasons) > 0)),
    CHECK ((sequence = 1) = (predecessor_evaluation_id IS NULL))
);
CREATE UNIQUE INDEX uq_licence_deadline_evaluations_seq ON licence_deadline_evaluations (tenant_id, permit_id, sequence);
CREATE UNIQUE INDEX uq_licence_deadline_evaluations_key ON licence_deadline_evaluations (tenant_id, idempotency_key);
CREATE INDEX idx_licence_deadline_evaluations_entity ON licence_deadline_evaluations (tenant_id, legal_entity_id, due_instant, evaluation_id);

CREATE TRIGGER licence_deadline_evaluations_append_only BEFORE UPDATE OR DELETE ON licence_deadline_evaluations
    FOR EACH ROW EXECUTE FUNCTION obligations_append_only();

ALTER TABLE licence_deadline_evaluations ENABLE ROW LEVEL SECURITY;
ALTER TABLE licence_deadline_evaluations FORCE ROW LEVEL SECURITY;
CREATE POLICY licence_deadline_evaluations_tenant ON licence_deadline_evaluations FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_obligations') THEN
        GRANT SELECT, INSERT ON licence_deadline_evaluations TO app_obligations;
    END IF;
END $$;

COMMENT ON TABLE licence_deadline_evaluations IS 'LEG-12 (Q8/Q9): certified licence/permit deadline evaluations, append-only chain per permit with successors on correction or rule version change (000021).';

COMMIT;
