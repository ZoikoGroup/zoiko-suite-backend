BEGIN;

-- scope_revision counts changes to WHAT a hold covers (scope text, custodians). It is
-- separate from revision, which counts every change, so a review or a status change
-- does not invalidate repository acknowledgements and an amendment does.
ALTER TABLE legal_holds ADD COLUMN IF NOT EXISTS scope_revision INTEGER NOT NULL DEFAULT 1;

-- hold_targets: the repositories/systems a hold must be preserved in. Preservation
-- there is confirmed by that system's receipt, never inferred from a notice sent.
CREATE TABLE IF NOT EXISTS hold_targets (
    target_id        UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    legal_hold_id    UUID         NOT NULL REFERENCES legal_holds (legal_hold_id),
    tenant_id        UUID,
    target_type      VARCHAR(64)  NOT NULL,
    target_ref       VARCHAR(256) NOT NULL,
    created_by_principal_id TEXT  NOT NULL,
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT now(),
    -- The latest receipt received. NULL until the system has reported.
    receipt_outcome        VARCHAR(16),
    receipt_scope_revision INTEGER,
    receipt_connector_version VARCHAR(64),
    receipt_protected_version_count INTEGER,
    receipt_checkpoint_at  TIMESTAMPTZ,
    receipt_failure_reason TEXT,
    receipt_recorded_by_principal_id TEXT,
    receipt_recorded_at    TIMESTAMPTZ,
    CONSTRAINT hold_targets_outcome_check CHECK (receipt_outcome IS NULL OR receipt_outcome IN ('ACK','FAILED')),
    CONSTRAINT hold_targets_unique UNIQUE (legal_hold_id, target_type, target_ref)
);
CREATE INDEX IF NOT EXISTS idx_hold_targets_hold ON hold_targets (legal_hold_id);

ALTER TABLE hold_targets ENABLE ROW LEVEL SECURITY;
ALTER TABLE hold_targets FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON hold_targets;
CREATE POLICY tenant_isolation_policy ON hold_targets
    FOR ALL
    USING (
        tenant_id IS NULL
        OR tenant_id::text = NULLIF(current_setting('app.tenant_id', true), '')
    )
    WITH CHECK (
        tenant_id IS NULL
        OR tenant_id::text = NULLIF(current_setting('app.tenant_id', true), '')
    );

COMMIT;
