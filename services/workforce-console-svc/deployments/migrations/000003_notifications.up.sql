-- In-app notifications from the register (ZS-PP-HR-020-R V2.0 F11; owner decisions
-- of 7 Dec 2026: a rejected handoff tells whoever requested it, and an undecided
-- leave request tells the configured HR contact two working days before it starts).
--
-- This is an outbox: the fact that a notice is owed is written in the same
-- transaction as the change that causes it, and a relay delivers it to
-- notification-svc. A notification service outage delays a notice, never loses it,
-- and never fails the HR change that caused it.
--
-- notification_key makes it idempotent: one notice per cause, however many times a
-- request is replayed or a sweep runs. Subject and body are fixed text built from
-- identifiers, codes and dates only: no name, reason or finding is stored here.

CREATE TABLE IF NOT EXISTS workforce_notifications (
    notification_id       UUID PRIMARY KEY,
    tenant_id             TEXT NOT NULL,
    legal_entity_id       TEXT NOT NULL,
    kind                  TEXT NOT NULL,
    notification_key      TEXT NOT NULL,
    recipient_principal_id TEXT NOT NULL,
    subject               TEXT NOT NULL,
    body                  TEXT NOT NULL,
    source_ref            TEXT NOT NULL,
    correlation_id        TEXT NOT NULL,
    status                TEXT NOT NULL DEFAULT 'PENDING',
    attempts              INTEGER NOT NULL DEFAULT 0,
    next_attempt_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- A fixed code (never the provider's text) saying why delivery gave up or last failed.
    last_error            TEXT,
    sent_at               TIMESTAMPTZ,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT workforce_notifications_kind_known CHECK (kind IN ('HANDOFF_REJECTED', 'LEAVE_ESCALATION')),
    CONSTRAINT workforce_notifications_status_known CHECK (status IN ('PENDING', 'SENT', 'FAILED')),
    CONSTRAINT workforce_notifications_attempts_nonneg CHECK (attempts >= 0),
    CONSTRAINT workforce_notifications_sent_matches CHECK ((status = 'SENT') = (sent_at IS NOT NULL)),
    CONSTRAINT workforce_notifications_key_unique UNIQUE (tenant_id, notification_key)
);

CREATE INDEX IF NOT EXISTS idx_workforce_notifications_due
    ON workforce_notifications (next_attempt_at, created_at) WHERE status = 'PENDING';

ALTER TABLE workforce_notifications ENABLE ROW LEVEL SECURITY;
ALTER TABLE workforce_notifications FORCE ROW LEVEL SECURITY;
CREATE POLICY workforce_notifications_tenant ON workforce_notifications FOR ALL
    USING (
        tenant_id = NULLIF(current_setting('app.tenant_id', true), '')
        OR COALESCE(NULLIF(current_setting('app.outbox_relay', true), ''), 'false') = 'true'
    )
    WITH CHECK (
        tenant_id = NULLIF(current_setting('app.tenant_id', true), '')
        OR COALESCE(NULLIF(current_setting('app.outbox_relay', true), ''), 'false') = 'true'
    );
