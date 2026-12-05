-- Workforce Console register (ZS-PP-HR-020-R V2.0 sections 05, 07, 08).
--
-- The register links to source records owned by other services
-- (source_service + source_ref); it never copies their personal data. Every
-- table carries tenant_id with FORCE row level security.

CREATE TABLE IF NOT EXISTS workforce_actions (
    action_id       UUID PRIMARY KEY,
    tenant_id       TEXT NOT NULL,
    legal_entity_id TEXT NOT NULL,
    action_type     TEXT NOT NULL,
    source_service  TEXT NOT NULL,
    source_ref      TEXT NOT NULL,
    employee_id     UUID,
    title           TEXT NOT NULL,
    owner_role      TEXT NOT NULL,
    assigned_to     TEXT,
    due_at          TIMESTAMPTZ,
    timezone        TEXT NOT NULL DEFAULT 'UTC',
    action_state    TEXT NOT NULL DEFAULT 'OPEN',
    privacy_class   TEXT NOT NULL DEFAULT 'INTERNAL',
    evidence_refs   JSONB NOT NULL DEFAULT '[]'::jsonb,
    submitted_by    TEXT,
    row_version     INTEGER NOT NULL DEFAULT 1,
    created_by      TEXT NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workforce_actions_type_known CHECK (action_type IN
        ('ONBOARDING', 'LEAVE', 'ELIGIBILITY', 'HR_CASE', 'LIFECYCLE')),
    CONSTRAINT workforce_actions_state_known CHECK (action_state IN
        ('OPEN', 'IN_PROGRESS', 'WAITING_REVIEW', 'BLOCKED', 'COMPLETED', 'CANCELLED')),
    CONSTRAINT workforce_actions_privacy_known CHECK (privacy_class IN
        ('INTERNAL', 'RESTRICTED', 'PRIVILEGED')),
    CONSTRAINT workforce_actions_version_positive CHECK (row_version >= 1)
);

-- One register entry per source record: registering the same record twice
-- resolves to the original instead of duplicating the work.
CREATE UNIQUE INDEX IF NOT EXISTS idx_workforce_actions_source
    ON workforce_actions (tenant_id, action_type, source_ref);

-- The list's keyset order: due date (undated last) then id.
CREATE INDEX IF NOT EXISTS idx_workforce_actions_list
    ON workforce_actions (tenant_id, legal_entity_id, action_state,
                          (COALESCE(due_at, TIMESTAMPTZ '9999-12-31 00:00:00+00')), action_id);

ALTER TABLE workforce_actions ENABLE ROW LEVEL SECURITY;
ALTER TABLE workforce_actions FORCE ROW LEVEL SECURITY;
CREATE POLICY workforce_actions_tenant ON workforce_actions FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

-- Immutable decision receipts: one per registration, assignment and transition,
-- written in the same transaction as the change. No UPDATE, no DELETE.
CREATE TABLE IF NOT EXISTS workforce_decision_receipts (
    seq               BIGSERIAL PRIMARY KEY,
    receipt_id        UUID NOT NULL UNIQUE,
    tenant_id         TEXT NOT NULL,
    action_id         UUID NOT NULL REFERENCES workforce_actions (action_id),
    kind              TEXT NOT NULL,
    from_state        TEXT,
    to_state          TEXT NOT NULL,
    actor_id          TEXT NOT NULL,
    reason            TEXT,
    evidence_ref      TEXT,
    policy_version    TEXT NOT NULL,
    resulting_version INTEGER NOT NULL,
    idempotency_key   TEXT NOT NULL,
    correlation_id    TEXT NOT NULL,
    occurred_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workforce_receipts_kind_known CHECK (kind IN ('REGISTERED', 'ASSIGNED', 'TRANSITION'))
);

-- A repeated idempotency key resolves to the first receipt (AT-13).
CREATE UNIQUE INDEX IF NOT EXISTS idx_workforce_receipts_idem
    ON workforce_decision_receipts (tenant_id, idempotency_key);
CREATE INDEX IF NOT EXISTS idx_workforce_receipts_action
    ON workforce_decision_receipts (tenant_id, action_id, seq);

ALTER TABLE workforce_decision_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE workforce_decision_receipts FORCE ROW LEVEL SECURITY;
CREATE POLICY workforce_receipts_tenant ON workforce_decision_receipts FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

CREATE OR REPLACE FUNCTION workforce_receipts_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'workforce_decision_receipts is append-only: % is not allowed; record a new receipt instead', TG_OP
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER workforce_receipts_no_update BEFORE UPDATE OR DELETE ON workforce_decision_receipts
    FOR EACH ROW EXECUTE FUNCTION workforce_receipts_immutable();
CREATE TRIGGER workforce_receipts_no_truncate BEFORE TRUNCATE ON workforce_decision_receipts
    FOR EACH STATEMENT EXECUTE FUNCTION workforce_receipts_immutable();

-- Transactional outbox, drained to Kafka by internal/outbox. The payload is
-- the full event envelope, built at write time with the request's actor and
-- correlation.
CREATE TABLE IF NOT EXISTS workforce_console_outbox (
    outbox_id    BIGSERIAL PRIMARY KEY,
    tenant_id    TEXT NOT NULL,
    object_id    UUID NOT NULL,
    event_type   TEXT NOT NULL,
    payload      JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at TIMESTAMPTZ,
    attempts     INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT,
    CONSTRAINT workforce_console_outbox_event_known CHECK (event_type IN
        ('workforce.action.registered', 'workforce.action.assigned', 'workforce.action.transitioned'))
);
CREATE INDEX IF NOT EXISTS idx_workforce_console_outbox_unpublished
    ON workforce_console_outbox (created_at, outbox_id) WHERE published_at IS NULL;

ALTER TABLE workforce_console_outbox ENABLE ROW LEVEL SECURITY;
ALTER TABLE workforce_console_outbox FORCE ROW LEVEL SECURITY;
CREATE POLICY workforce_outbox_tenant ON workforce_console_outbox FOR ALL
    USING (
        tenant_id = NULLIF(current_setting('app.tenant_id', true), '')
        OR COALESCE(NULLIF(current_setting('app.outbox_relay', true), ''), 'false') = 'true'
    )
    WITH CHECK (
        tenant_id = NULLIF(current_setting('app.tenant_id', true), '')
        OR COALESCE(NULLIF(current_setting('app.outbox_relay', true), ''), 'false') = 'true'
    );
