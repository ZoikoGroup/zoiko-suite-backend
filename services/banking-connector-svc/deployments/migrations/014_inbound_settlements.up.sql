-- Migration: 014_inbound_settlements.up.sql
--
-- CTO directive ZS-BNK05-CTO-001 D5.1/D5.3/D5.4: Banking owns the confirmation of inbound money. A credit on an ACCEPTED
-- statement, normalized to a canonical transaction (BNK-04), is classified and CONFIRMED here, once, under a business
-- settlement key; only then is "Banking.InboundSettlementConfirmed" announced (outbox, same transaction). Receipt creation
-- (AR-08), accounting (GL) and reconciliation (BNK-05) consume that fact; none of them confirms settlement.
--
--   * bank_inbound_settlements:          one row per confirmed (or duplicate-recorded) credit. Immutable. UNIQUE per tenant on the
--                                        canonical transaction and on the business settlement key, so a re-ingested or
--                                        provider-repeated credit cannot confirm twice.
--   * bank_inbound_settlement_reversals: a linked, compensating record (return, recall, bank error). At most one per settlement.
--                                        The settlement row is never edited or deleted.
--
-- New tables only; nothing existing is rewritten. FORCE RLS on both. Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS bank_inbound_settlements (
    settlement_id       VARCHAR(64)   PRIMARY KEY DEFAULT gen_random_uuid()::text,
    tenant_id           VARCHAR(64)   NOT NULL,
    legal_entity_id     VARCHAR(64)   NOT NULL,
    bank_account_id     VARCHAR(64)   NOT NULL,
    transaction_id      VARCHAR(64)   NOT NULL REFERENCES bank_transactions_canonical (transaction_id),
    transaction_version INT           NOT NULL,
    settlement_key      VARCHAR(128)  NOT NULL,
    classification      VARCHAR(24)   NOT NULL,
    status              VARCHAR(16)   NOT NULL,
    identified          BOOLEAN       NOT NULL,
    customer_reference  VARCHAR(255)  NOT NULL DEFAULT '',
    provider_alias      VARCHAR(255)  NOT NULL DEFAULT '',
    amount              NUMERIC       NOT NULL,
    currency            VARCHAR(16)   NOT NULL,
    value_date          DATE          NOT NULL,
    booking_date        DATE          NOT NULL,
    duplicate_of        VARCHAR(64)   REFERENCES bank_inbound_settlements (settlement_id),
    reason              VARCHAR(500)  NOT NULL,
    confirmed_by        VARCHAR(128)  NOT NULL,
    confirmed_at        TIMESTAMPTZ   NOT NULL DEFAULT now(),
    correlation_id      VARCHAR(128)  NOT NULL DEFAULT '',
    CONSTRAINT inbound_settlement_one_per_transaction UNIQUE (tenant_id, transaction_id),
    CONSTRAINT inbound_settlement_classification CHECK (classification IN
        ('CUSTOMER_RECEIPT', 'TRANSFER', 'FINANCING', 'INTEREST', 'REFUND', 'OTHER', 'DUPLICATE')),
    CONSTRAINT inbound_settlement_status CHECK (status IN ('CONFIRMED', 'UNIDENTIFIED', 'DUPLICATE')),
    -- Only a customer receipt can be unidentified; a duplicate names the settlement it duplicates and nothing else does.
    CONSTRAINT inbound_settlement_shape CHECK (
        (status = 'DUPLICATE') = (classification = 'DUPLICATE')
        AND (status = 'DUPLICATE') = (duplicate_of IS NOT NULL)
        AND (status = 'UNIDENTIFIED') = (classification = 'CUSTOMER_RECEIPT' AND NOT identified)
        AND (identified OR customer_reference = '')),
    CONSTRAINT inbound_settlement_amount CHECK (amount > 0 AND scale(amount) <= 4 AND abs(amount) < 1e14),
    CONSTRAINT inbound_settlement_reason_not_blank CHECK (length(btrim(reason)) > 0)
);

-- One CONFIRMED/UNIDENTIFIED settlement per business key (duplicates are recorded beside it, not instead of it).
CREATE UNIQUE INDEX IF NOT EXISTS uq_inbound_settlement_business_key
    ON bank_inbound_settlements (tenant_id, settlement_key) WHERE status <> 'DUPLICATE';
CREATE INDEX IF NOT EXISTS idx_inbound_settlement_scope ON bank_inbound_settlements (tenant_id, legal_entity_id, status);

CREATE TABLE IF NOT EXISTS bank_inbound_settlement_reversals (
    reversal_id        VARCHAR(64)  PRIMARY KEY DEFAULT gen_random_uuid()::text,
    tenant_id          VARCHAR(64)  NOT NULL,
    settlement_id      VARCHAR(64)  NOT NULL REFERENCES bank_inbound_settlements (settlement_id),
    reason             VARCHAR(500) NOT NULL,
    evidence_reference VARCHAR(255) NOT NULL,
    reversed_by        VARCHAR(128) NOT NULL,
    reversed_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    correlation_id     VARCHAR(128) NOT NULL DEFAULT '',
    CONSTRAINT inbound_settlement_reversal_once UNIQUE (settlement_id),
    CONSTRAINT inbound_settlement_reversal_text CHECK (length(btrim(reason)) > 0 AND length(btrim(evidence_reference)) > 0)
);

CREATE OR REPLACE FUNCTION reject_inbound_settlement_mutation() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION '% rows are append-only evidence', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['bank_inbound_settlements', 'bank_inbound_settlement_reversals'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_policy ON %I', t);
        EXECUTE format('CREATE POLICY tenant_isolation_policy ON %I FOR ALL USING (tenant_id = NULLIF(current_setting(''app.tenant_id'', true), '''')) WITH CHECK (tenant_id = NULLIF(current_setting(''app.tenant_id'', true), ''''))', t);
        EXECUTE format('DROP TRIGGER IF EXISTS trg_inbound_settlement_append_only ON %I', t);
        EXECUTE format('CREATE TRIGGER trg_inbound_settlement_append_only BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION reject_inbound_settlement_mutation()', t);
    END LOOP;
END $$;

COMMIT;
