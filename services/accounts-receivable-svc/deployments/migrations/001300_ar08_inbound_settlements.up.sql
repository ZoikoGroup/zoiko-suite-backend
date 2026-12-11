-- Migration: 001300_ar08_inbound_settlements.up.sql
-- AR-08 consumption of Banking.InboundSettlementConfirmed.v1 / Reversed.v1 (CTO directive ZS-BNK05-CTO-001 D5).
-- Banking owns settlement finality and classification; AR owns the receipt. Settlement, receipt, posting, match, certification
-- and application stay distinct states: this migration only records which Banking settlement produced which AR-08 receipt, and
-- never posts to the GL and never invents a customer.
--   ar08_inbound_inbox           event-id dedupe (at-least-once delivery); outcome is the audit of what was done with the event
--   ar08_inbound_settlements     one row per Banking settlement: the link settlement -> receipt, and the reversal state machine
--   ar08_unidentified_cash       triage record for a credit Banking could not attribute to a customer (Treasury triages, AR investigates)
--   ar08_inbound_dead_letters    messages that could not be processed (malformed, or still failing after retries) -- parked, never dropped

CREATE TABLE IF NOT EXISTS ar08_inbound_inbox (
    tenant_id     UUID         NOT NULL,
    event_id      VARCHAR(128) NOT NULL CHECK (event_id <> ''),
    event_type    VARCHAR(160) NOT NULL,
    settlement_id UUID,
    outcome       VARCHAR(40)  NOT NULL DEFAULT 'PROCESSING',
    received_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, event_id)
);

CREATE TABLE IF NOT EXISTS ar08_inbound_settlements (
    tenant_id          UUID          NOT NULL,
    settlement_id      UUID          NOT NULL,
    legal_entity_id    UUID          NOT NULL,
    settlement_key     VARCHAR(160)  NOT NULL CHECK (settlement_key <> ''),
    bank_transaction_id UUID         NOT NULL,
    classification     VARCHAR(24)   NOT NULL
        CONSTRAINT ar08_inbound_classification CHECK (classification IN ('CUSTOMER_RECEIPT','TRANSFER','FINANCING','INTEREST','REFUND','OTHER')),
    amount             NUMERIC(20,4) NOT NULL CHECK (amount > 0),
    currency           CHAR(3)       NOT NULL,
    value_date         DATE,
    identified         BOOLEAN,
    customer_reference VARCHAR(255)  NOT NULL DEFAULT '',
    -- RECEIPTED: an AR-08 receipt exists / was linked. NOT_AR_CASH: Banking classified it as not customer cash, so AR does nothing.
    -- REVERSED: Banking reversed it after confirming. REVERSAL_FIRST: the reversal arrived before the confirmation (out of order);
    -- the later confirmation then creates no receipt.
    state              VARCHAR(16)   NOT NULL
        CONSTRAINT ar08_inbound_state CHECK (state IN ('RECEIPTED','NOT_AR_CASH','REVERSED','REVERSAL_FIRST')),
    receipt_id         UUID REFERENCES ar08_receipts(receipt_id),
    reversal_id        UUID,
    reversal_reason    VARCHAR(500),
    reversed_at        TIMESTAMPTZ,
    first_event_id     VARCHAR(128)  NOT NULL,
    created_at         TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, settlement_id),
    CONSTRAINT uq_ar08_inbound_key UNIQUE (tenant_id, settlement_key),
    CONSTRAINT uq_ar08_inbound_bank_txn UNIQUE (tenant_id, bank_transaction_id),
    CONSTRAINT ar08_inbound_receipt_state CHECK (state <> 'RECEIPTED' OR receipt_id IS NOT NULL)
);

CREATE TABLE IF NOT EXISTS ar08_unidentified_cash (
    tenant_id        UUID          NOT NULL,
    receipt_id       UUID          NOT NULL REFERENCES ar08_receipts(receipt_id),
    legal_entity_id  UUID          NOT NULL,
    settlement_id    UUID          NOT NULL,
    status           VARCHAR(16)   NOT NULL DEFAULT 'OPEN'
        CONSTRAINT ar08_unidentified_status CHECK (status IN ('OPEN','INVESTIGATING','RESOLVED','REVERSED')),
    triage_owner     VARCHAR(255),
    investigator     VARCHAR(255),
    opened_at        TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
    resolved_at      TIMESTAMPTZ,
    updated_at       TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, receipt_id)
);
CREATE INDEX IF NOT EXISTS idx_ar08_unidentified_open ON ar08_unidentified_cash (tenant_id, legal_entity_id, opened_at) WHERE status IN ('OPEN','INVESTIGATING');

-- A dead letter is operational, not tenant data a caller reads; the tenant of a malformed message may be unknown, so this
-- table carries no tenant policy. Access is the service role only.
CREATE TABLE IF NOT EXISTS ar08_inbound_dead_letters (
    dead_letter_id UUID PRIMARY KEY,
    topic          VARCHAR(255) NOT NULL,
    partition_no   INTEGER      NOT NULL,
    offset_no      BIGINT       NOT NULL,
    message_value  BYTEA        NOT NULL,
    reason         TEXT         NOT NULL,
    attempts       INTEGER      NOT NULL,
    status         VARCHAR(10)  NOT NULL DEFAULT 'OPEN' CHECK (status IN ('OPEN','REPLAYED')),
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    replayed_at    TIMESTAMPTZ,
    CONSTRAINT uq_ar08_dead_letter_offset UNIQUE (topic, partition_no, offset_no)
);

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['ar08_inbound_inbox','ar08_inbound_settlements','ar08_unidentified_cash'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_policy ON %I', t);
        EXECUTE format($p$CREATE POLICY tenant_isolation_policy ON %I FOR ALL
            USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)
            WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)$p$, t);
    END LOOP;
END $$;

-- A settlement's identity facts never change; only its state / receipt link / reversal columns move. Nothing is deleted.
CREATE OR REPLACE FUNCTION ar08_guard_inbound_settlement() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'AR08_INBOUND_NOT_DELETABLE: an inbound settlement record is never deleted';
    END IF;
    IF NEW.settlement_id <> OLD.settlement_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.legal_entity_id <> OLD.legal_entity_id
       OR NEW.settlement_key <> OLD.settlement_key OR NEW.bank_transaction_id <> OLD.bank_transaction_id
       OR NEW.amount <> OLD.amount OR NEW.currency <> OLD.currency THEN
        RAISE EXCEPTION 'AR08_INBOUND_IMMUTABLE: the settlement identity facts never change';
    END IF;
    IF OLD.state = 'REVERSED' AND NEW.state <> 'REVERSED' THEN
        RAISE EXCEPTION 'AR08_INBOUND_REVERSED: a reversed settlement is not revived';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS ar08_inbound_settlement_guard ON ar08_inbound_settlements;
CREATE TRIGGER ar08_inbound_settlement_guard BEFORE UPDATE OR DELETE ON ar08_inbound_settlements FOR EACH ROW EXECUTE FUNCTION ar08_guard_inbound_settlement();
