-- Cross-domain handoff (ZS-PP-HR-020-R V2.0 journey J06, AT-14, section 08).
--
-- A completed HR action is published to a consumer (Payroll). HR completion and
-- the consumer's acknowledgement are separate facts: the action stays COMPLETED
-- and the handoff has its own state, so a failed downstream command is shown on
-- its own and nothing is implied complete before the consumer answers.
-- No personal data is copied: the handoff links the action and the employee by id.

CREATE TABLE IF NOT EXISTS workforce_handoffs (
    handoff_id       UUID PRIMARY KEY,
    tenant_id        TEXT NOT NULL,
    legal_entity_id  TEXT NOT NULL,
    action_id        UUID NOT NULL REFERENCES workforce_actions (action_id),
    action_type      TEXT NOT NULL,
    employee_id      UUID NOT NULL,
    destination      TEXT NOT NULL,
    -- The receipt that recorded the move to COMPLETED: the HR decision being published.
    source_event_id  UUID NOT NULL,
    action_version   INTEGER NOT NULL,
    handoff_state    TEXT NOT NULL DEFAULT 'PENDING',
    attempts         INTEGER NOT NULL DEFAULT 1,
    ack_ref          TEXT,
    reason_code      TEXT,
    requested_by     TEXT NOT NULL,
    acknowledged_by  TEXT,
    acknowledged_at  TIMESTAMPTZ,
    privacy_class    TEXT NOT NULL DEFAULT 'INTERNAL',
    row_version      INTEGER NOT NULL DEFAULT 1,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workforce_handoffs_destination_known CHECK (destination IN ('PAYROLL')),
    CONSTRAINT workforce_handoffs_state_known CHECK (handoff_state IN ('PENDING', 'ACKNOWLEDGED', 'REJECTED')),
    CONSTRAINT workforce_handoffs_type_known CHECK (action_type IN ('ONBOARDING', 'LEAVE', 'LIFECYCLE')),
    CONSTRAINT workforce_handoffs_privacy_known CHECK (privacy_class IN ('INTERNAL', 'RESTRICTED', 'PRIVILEGED')),
    CONSTRAINT workforce_handoffs_version_positive CHECK (row_version >= 1 AND attempts >= 1),
    -- A rejection carries its code; an acknowledgement does not.
    CONSTRAINT workforce_handoffs_reason_matches_state CHECK (
        (handoff_state = 'REJECTED') = (reason_code IS NOT NULL))
);

-- One handoff per action and destination. A rejected one is retried (attempts+1),
-- never duplicated.
CREATE UNIQUE INDEX IF NOT EXISTS idx_workforce_handoffs_action
    ON workforce_handoffs (tenant_id, action_id, destination);
CREATE INDEX IF NOT EXISTS idx_workforce_handoffs_list
    ON workforce_handoffs (tenant_id, legal_entity_id, handoff_state, created_at DESC, handoff_id);

ALTER TABLE workforce_handoffs ENABLE ROW LEVEL SECURITY;
ALTER TABLE workforce_handoffs FORCE ROW LEVEL SECURITY;
CREATE POLICY workforce_handoffs_tenant ON workforce_handoffs FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

-- Immutable handoff receipts: one per request, acknowledgement, rejection and
-- retry, written in the same transaction as the change. No UPDATE, no DELETE.
CREATE TABLE IF NOT EXISTS workforce_handoff_receipts (
    seq               BIGSERIAL PRIMARY KEY,
    receipt_id        UUID NOT NULL UNIQUE,
    tenant_id         TEXT NOT NULL,
    handoff_id        UUID NOT NULL REFERENCES workforce_handoffs (handoff_id),
    kind              TEXT NOT NULL,
    from_state        TEXT,
    to_state          TEXT NOT NULL,
    actor_id          TEXT NOT NULL,
    ack_ref           TEXT,
    reason_code       TEXT,
    policy_version    TEXT NOT NULL,
    resulting_version INTEGER NOT NULL,
    idempotency_key   TEXT NOT NULL,
    correlation_id    TEXT NOT NULL,
    occurred_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workforce_handoff_receipts_kind_known CHECK (kind IN ('REQUESTED', 'ACKNOWLEDGED', 'REJECTED', 'RETRIED'))
);

-- A repeated idempotency key resolves to the first receipt.
CREATE UNIQUE INDEX IF NOT EXISTS idx_workforce_handoff_receipts_idem
    ON workforce_handoff_receipts (tenant_id, idempotency_key);
CREATE INDEX IF NOT EXISTS idx_workforce_handoff_receipts_handoff
    ON workforce_handoff_receipts (tenant_id, handoff_id, seq);

ALTER TABLE workforce_handoff_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE workforce_handoff_receipts FORCE ROW LEVEL SECURITY;
CREATE POLICY workforce_handoff_receipts_tenant ON workforce_handoff_receipts FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

CREATE OR REPLACE FUNCTION workforce_handoff_receipts_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'workforce_handoff_receipts is append-only: % is not allowed; record a new receipt instead', TG_OP
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER workforce_handoff_receipts_no_update BEFORE UPDATE OR DELETE ON workforce_handoff_receipts
    FOR EACH ROW EXECUTE FUNCTION workforce_handoff_receipts_immutable();
CREATE TRIGGER workforce_handoff_receipts_no_truncate BEFORE TRUNCATE ON workforce_handoff_receipts
    FOR EACH STATEMENT EXECUTE FUNCTION workforce_handoff_receipts_immutable();

-- The outbox learns the three handoff events.
ALTER TABLE workforce_console_outbox DROP CONSTRAINT IF EXISTS workforce_console_outbox_event_known;
ALTER TABLE workforce_console_outbox ADD CONSTRAINT workforce_console_outbox_event_known CHECK (event_type IN
    ('workforce.action.registered', 'workforce.action.assigned', 'workforce.action.transitioned',
     'workforce.handoff.requested', 'workforce.handoff.acknowledged', 'workforce.handoff.rejected'));
