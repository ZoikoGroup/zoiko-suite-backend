-- retention-registry-svc: legal-hold lifecycle, review dates and an event history.
--
-- Source: ZS-SVC-S-001 §5.5 (hold model: status, issued_by / approved_by,
-- release_approved_by, audit_refs) and Dashboard 26 §05 (lifecycle, review).
--
-- hold_status was ACTIVE | RELEASED. It becomes
--
--   DRAFT             prepared, no protection implied
--   APPROVAL_PENDING  submitted; waiting for an approver other than its maker
--   ACTIVE            protecting
--   RELEASE_PENDING   release requested; STILL PROTECTING until the release is made
--   RELEASED          no longer protecting
--   VOIDED            abandoned before activation
--
-- ACTIVE and RELEASE_PENDING are the two statuses that block disposal. DRAFT and
-- APPROVAL_PENDING do not: a hold that has not been approved is not yet an
-- obligation the system enforces, and the UI says so. Whatever reads "is this
-- held?" must use that pair, never a single status.
--
-- A review being overdue changes nothing here: review dates are metadata and
-- protection stays ACTIVE until it is released.
--
-- Coverage ("PARTIALLY_APPLIED" in the spec) is a separate axis from the
-- case lifecycle and is added with preservation-target receipts, not as a status.
BEGIN;

ALTER TABLE legal_holds
    ADD COLUMN IF NOT EXISTS matter_ref               VARCHAR(255),
    ADD COLUMN IF NOT EXISTS title                    VARCHAR(255),
    ADD COLUMN IF NOT EXISTS owner_principal_id       TEXT,
    ADD COLUMN IF NOT EXISTS review_cadence_days      INTEGER,
    ADD COLUMN IF NOT EXISTS next_review_at           TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_reviewed_at         TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS revision                 INTEGER     NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS submitted_by_principal_id TEXT,
    ADD COLUMN IF NOT EXISTS submitted_at             TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS approved_by_principal_id TEXT,
    ADD COLUMN IF NOT EXISTS approved_at              TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS activated_at             TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS release_requested_by_principal_id TEXT,
    ADD COLUMN IF NOT EXISTS release_requested_at     TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS release_reason           TEXT,
    ADD COLUMN IF NOT EXISTS voided_by_principal_id   TEXT,
    ADD COLUMN IF NOT EXISTS voided_at                TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS void_reason              TEXT;

ALTER TABLE legal_holds ADD CONSTRAINT legal_holds_review_cadence_check
    CHECK (review_cadence_days IS NULL OR review_cadence_days BETWEEN 1 AND 3650) NOT VALID;

ALTER TABLE legal_holds DROP CONSTRAINT IF EXISTS legal_holds_status_check;
ALTER TABLE legal_holds ADD CONSTRAINT legal_holds_status_check
    CHECK (hold_status IN ('DRAFT','APPROVAL_PENDING','ACTIVE','RELEASE_PENDING','RELEASED','VOIDED')) NOT VALID;

-- Every hold that exists today was created ACTIVE and has been protecting since it
-- was created.
UPDATE legal_holds SET activated_at = started_at WHERE activated_at IS NULL AND hold_status IN ('ACTIVE','RELEASED');

-- The scope index served resolve for ACTIVE holds only. RELEASE_PENDING blocks too.
DROP INDEX IF EXISTS idx_legal_holds_scope;
CREATE INDEX idx_legal_holds_scope
    ON legal_holds (record_class, tenant_id, entity_ref)
    WHERE hold_status IN ('ACTIVE','RELEASE_PENDING');

CREATE INDEX IF NOT EXISTS idx_legal_holds_review
    ON legal_holds (tenant_id, next_review_at)
    WHERE hold_status IN ('ACTIVE','RELEASE_PENDING') AND next_review_at IS NOT NULL;

-- ── hold_events: append-only history of everything done to a hold ────────────
CREATE TABLE IF NOT EXISTS hold_events (
    event_id        UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    legal_hold_id   UUID         NOT NULL REFERENCES legal_holds (legal_hold_id),
    -- Copied from the hold so the row can carry the same tenant policy.
    tenant_id       UUID,
    event_type      VARCHAR(64)  NOT NULL,
    actor_principal_id TEXT      NOT NULL,
    revision        INTEGER      NOT NULL,
    detail          JSONB        NOT NULL DEFAULT '{}',
    correlation_id  VARCHAR(128),
    occurred_at     TIMESTAMPTZ  NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_hold_events_hold ON hold_events (legal_hold_id, occurred_at);

ALTER TABLE hold_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE hold_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON hold_events;
CREATE POLICY tenant_isolation_policy ON hold_events
    FOR ALL
    USING (
        tenant_id IS NULL
        OR tenant_id::text = NULLIF(current_setting('app.tenant_id', true), '')
    )
    WITH CHECK (
        tenant_id IS NULL
        OR tenant_id::text = NULLIF(current_setting('app.tenant_id', true), '')
    );

-- History is evidence: it can be added to and never changed or removed.
CREATE OR REPLACE FUNCTION hold_events_append_only() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'hold_events is append-only';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_hold_events_append_only ON hold_events;
CREATE TRIGGER trg_hold_events_append_only
    BEFORE UPDATE OR DELETE ON hold_events
    FOR EACH ROW EXECUTE FUNCTION hold_events_append_only();

COMMIT;
