-- Migration: 001400_ar08_unidentified_cash_triage.up.sql
-- D5.3 (CTO directive ZS-BNK05-CTO-001): unidentified customer cash. Treasury triages, AR investigates and allocates, aging / owner /
-- evidence / escalation are tracked, and a customer is NEVER assigned without a person identifying one. Nothing here posts to the GL:
-- the accounting treatment of unidentified cash needs Accounting approval, so this only moves the AR-side case and, on identification,
-- sets the receipt's customer. The state names and commands are engineering's proposal (the specifications define none).
--
--   OPEN -> INVESTIGATING (Treasury assigns an AR investigator) -> RESOLVED (customer identified)
--                                                              \-> REFERRED_TO_TREASURY (unknown credit type: Treasury's case)
--   REVERSED is set by the Banking reversal consumer, from OPEN or INVESTIGATING.

ALTER TABLE ar08_unidentified_cash ALTER COLUMN status TYPE VARCHAR(24);
ALTER TABLE ar08_unidentified_cash DROP CONSTRAINT IF EXISTS ar08_unidentified_status;
ALTER TABLE ar08_unidentified_cash ADD CONSTRAINT ar08_unidentified_status
    CHECK (status IN ('OPEN','INVESTIGATING','RESOLVED','REFERRED_TO_TREASURY','REVERSED'));

ALTER TABLE ar08_unidentified_cash
    ADD COLUMN IF NOT EXISTS assigned_by            VARCHAR(255),
    ADD COLUMN IF NOT EXISTS assigned_at            TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS escalated_at           TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS escalated_by           VARCHAR(255),
    ADD COLUMN IF NOT EXISTS escalation_reason      VARCHAR(500),
    ADD COLUMN IF NOT EXISTS resolution             VARCHAR(24),
    ADD COLUMN IF NOT EXISTS resolved_customer_id   UUID,
    ADD COLUMN IF NOT EXISTS resolution_reason      VARCHAR(500),
    ADD COLUMN IF NOT EXISTS resolution_evidence_id VARCHAR(255),
    ADD COLUMN IF NOT EXISTS resolved_by            VARCHAR(255),
    ADD COLUMN IF NOT EXISTS version                INTEGER NOT NULL DEFAULT 1;

ALTER TABLE ar08_unidentified_cash DROP CONSTRAINT IF EXISTS ar08_unidentified_shape;
ALTER TABLE ar08_unidentified_cash ADD CONSTRAINT ar08_unidentified_shape CHECK (
    (status = 'OPEN' AND investigator IS NULL)
 OR (status = 'INVESTIGATING' AND investigator IS NOT NULL AND triage_owner IS NOT NULL)
 OR (status = 'RESOLVED' AND resolution = 'CUSTOMER_IDENTIFIED' AND resolved_customer_id IS NOT NULL AND resolved_by IS NOT NULL
        AND COALESCE(resolution_evidence_id,'') <> '' AND COALESCE(resolution_reason,'') <> '')
 OR (status = 'REFERRED_TO_TREASURY' AND resolution = 'REFERRED_TO_TREASURY' AND resolved_by IS NOT NULL AND COALESCE(resolution_reason,'') <> '')
 OR status = 'REVERSED');
-- A resolver is never the person who triaged: Treasury's triage and AR's allocation stay separate.
ALTER TABLE ar08_unidentified_cash DROP CONSTRAINT IF EXISTS ar08_unidentified_sod;
ALTER TABLE ar08_unidentified_cash ADD CONSTRAINT ar08_unidentified_sod CHECK (resolved_by IS NULL OR triage_owner IS NULL OR resolved_by <> triage_owner);

-- Append-only evidence trail of everything done to a case.
CREATE TABLE IF NOT EXISTS ar08_unidentified_cash_events (
    event_id      UUID PRIMARY KEY,
    seq           BIGSERIAL     NOT NULL,
    tenant_id     UUID          NOT NULL,
    receipt_id    UUID          NOT NULL REFERENCES ar08_receipts(receipt_id),
    kind          VARCHAR(16)   NOT NULL CHECK (kind IN ('ASSIGN','FINDING','ESCALATE','RESOLVE','REFER')),
    actor         VARCHAR(255)  NOT NULL,
    note          VARCHAR(1000) NOT NULL DEFAULT '',
    evidence_id   VARCHAR(255)  NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ   NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_ar08_unidentified_events ON ar08_unidentified_cash_events (tenant_id, receipt_id, seq);
DROP TRIGGER IF EXISTS ar08_unidentified_events_append_only ON ar08_unidentified_cash_events;
CREATE TRIGGER ar08_unidentified_events_append_only BEFORE UPDATE OR DELETE ON ar08_unidentified_cash_events FOR EACH ROW EXECUTE FUNCTION ar_forbid_mutation();
ALTER TABLE ar08_unidentified_cash_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE ar08_unidentified_cash_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON ar08_unidentified_cash_events;
CREATE POLICY tenant_isolation_policy ON ar08_unidentified_cash_events FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID);
