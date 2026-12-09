BEGIN;

-- Downstream systems a withdrawal must reach, and what each has confirmed.
-- A row is declared PENDING and moves to ACKNOWLEDGED or FAILED as that system reports;
-- it is the only mutable evidence table in this service, so every change to it is also
-- counted (retry_count) rather than overwritten silently. The withdrawal receipt itself
-- stays append-only.
CREATE TABLE IF NOT EXISTS withdrawal_propagation_targets (
    target_id               UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id               UUID         NOT NULL,
    consent_receipt_id      UUID         NOT NULL REFERENCES consent_receipts (consent_receipt_id),
    withdrawal_receipt_id   UUID         NOT NULL REFERENCES withdrawal_receipts (withdrawal_receipt_id),
    target_system_id        VARCHAR(128) NOT NULL,
    status                  VARCHAR(16)  NOT NULL DEFAULT 'PENDING',
    requested_at            TIMESTAMPTZ  NOT NULL DEFAULT now(),
    requested_by_principal_id TEXT       NOT NULL,
    ack_at                  TIMESTAMPTZ,
    observed_effect_at      TIMESTAMPTZ,
    retry_count             INTEGER      NOT NULL DEFAULT 0,
    error_reason            TEXT,
    last_reported_by_principal_id TEXT,
    last_reported_at        TIMESTAMPTZ,
    CONSTRAINT withdrawal_propagation_status_check CHECK (status IN ('PENDING','ACKNOWLEDGED','FAILED')),
    CONSTRAINT withdrawal_propagation_unique UNIQUE (withdrawal_receipt_id, target_system_id)
);
CREATE INDEX IF NOT EXISTS idx_withdrawal_propagation_consent ON withdrawal_propagation_targets (consent_receipt_id);

ALTER TABLE withdrawal_propagation_targets ENABLE ROW LEVEL SECURITY;
ALTER TABLE withdrawal_propagation_targets FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON withdrawal_propagation_targets;
CREATE POLICY tenant_isolation_policy ON withdrawal_propagation_targets
    FOR ALL
    USING (tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''));

COMMIT;
