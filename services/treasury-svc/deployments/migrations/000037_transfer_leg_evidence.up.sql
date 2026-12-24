-- Migration 000037: each leg of a treasury transfer carries its own bank evidence and dates (tracker TR-05c3; CTO
-- directives ZS-FIN-CTO-002 T8 "For each transfer leg authenticate actual debit/credit settlement evidence and
-- value/effective dates ... no assumption both legs settle together ... Without approved in-transit policy, hold
-- accounting exception and block affected close", ZS-FIN-CTO-003 Q18 "do not fabricate date"; SPEC_DEVIATIONS B49).
--
-- 1. treasury_inbound_transfer_credits: banking-connector-svc's confirmed inbound settlements (D5) a person classified
--    TRANSFER, into a bank account treasury holds, as delivered. Nothing matches them to a transfer automatically.
-- 2. treasury_inbound_transfer_credit_reversals: Banking reversed a TRANSFER credit (its compensating record). Kept even
--    when it arrives before the credit, so the credit is never taken as live evidence.
-- 3. treasury_transfer_leg_evidence: written once per leg and evidence.
--    DEBIT  - payment-status-svc's statement-proven settlement of the payment that settled the transfer (TR-05c2): the
--             paying account's statement line, its booking date and the bank's value date. One per transfer.
--    CREDIT - a confirmed inbound credit a person linked to the transfer: the receiving account, its booking date and
--             the bank's value date. At most one that Banking has not reversed; a reversed one stays, as history.
--    A value date the bank did not give is NULL (unknown), never the booking date.
-- Whether the legs agree (an accounting exception when their value dates differ) is derived from these rows on read,
-- so a reversal or a later credit is reflected at once; nothing stored can go stale.

CREATE TABLE IF NOT EXISTS treasury_inbound_transfer_credits (
    tenant_id           VARCHAR(255) NOT NULL,
    settlement_id       TEXT         NOT NULL CHECK (btrim(settlement_id) <> ''),
    legal_entity_id     VARCHAR(255) NOT NULL,
    bank_account_id     UUID         NOT NULL REFERENCES bank_accounts (bank_account_id),
    transaction_id      TEXT         NOT NULL,
    -- Exact, as the bank evidence carries it: never rounded to the transfer's scale.
    amount              NUMERIC      NOT NULL CHECK (amount > 0),
    currency_code       VARCHAR(3)   NOT NULL,
    booking_date        DATE         NOT NULL,
    bank_value_date     DATE,
    customer_reference  TEXT         NOT NULL DEFAULT '',
    source_event_id     TEXT         NOT NULL,
    source_payload_hash TEXT         NOT NULL,
    received_at         TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, settlement_id)
);

CREATE TABLE IF NOT EXISTS treasury_inbound_transfer_credit_reversals (
    tenant_id       VARCHAR(255) NOT NULL,
    settlement_id   TEXT         NOT NULL CHECK (btrim(settlement_id) <> ''),
    reversal_id     TEXT         NOT NULL,
    reason          TEXT         NOT NULL DEFAULT '',
    source_event_id TEXT         NOT NULL,
    received_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, settlement_id)
);

CREATE TABLE IF NOT EXISTS treasury_transfer_leg_evidence (
    tenant_id          VARCHAR(255) NOT NULL,
    transfer_id        UUID         NOT NULL REFERENCES treasury_transfers (transfer_id),
    leg                VARCHAR(6)   NOT NULL CHECK (leg IN ('DEBIT', 'CREDIT')),
    legal_entity_id    VARCHAR(255) NOT NULL,
    bank_account_id    UUID         NOT NULL,
    booking_date       DATE         NOT NULL,
    value_date         DATE,
    evidence_reference TEXT         NOT NULL CHECK (btrim(evidence_reference) <> ''),
    payment_id         TEXT,
    settlement_id      TEXT,
    source_event_id    TEXT         NOT NULL CHECK (btrim(source_event_id) <> ''),
    recorded_by        VARCHAR(128) NOT NULL CHECK (btrim(recorded_by) <> ''),
    recorded_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, transfer_id, leg, evidence_reference),
    CONSTRAINT transfer_leg_source CHECK (
        (leg = 'DEBIT' AND payment_id IS NOT NULL AND settlement_id IS NULL)
        OR (leg = 'CREDIT' AND settlement_id IS NOT NULL AND payment_id IS NULL)),
    CONSTRAINT transfer_leg_credit FOREIGN KEY (tenant_id, settlement_id)
        REFERENCES treasury_inbound_transfer_credits (tenant_id, settlement_id)
);

-- One debit leg per transfer; one statement line evidences one transfer's debit; one inbound credit one transfer's credit.
CREATE UNIQUE INDEX IF NOT EXISTS ux_transfer_leg_one_debit
    ON treasury_transfer_leg_evidence (tenant_id, transfer_id) WHERE leg = 'DEBIT';
CREATE UNIQUE INDEX IF NOT EXISTS ux_transfer_leg_evidence_reference
    ON treasury_transfer_leg_evidence (tenant_id, leg, evidence_reference);

-- The rules hold for any writer: every row is written once and never changed or removed, and a leg is the transfer's
-- own (its tenant, the paying or receiving account and entity, the payment that settled it, an exact live credit).
CREATE OR REPLACE FUNCTION reject_transfer_evidence_change() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION '% rows are bank evidence: written once, never changed or removed', TG_TABLE_NAME
        USING ERRCODE = 'ZK002';
END $$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION guard_transfer_leg_evidence() RETURNS TRIGGER AS $$
DECLARE
    t RECORD;
    acct RECORD;
    c RECORD;
BEGIN
    -- Lock the transfer: a transfer's legs are written one at a time.
    SELECT tenant_id, source_bank_account_id, target_bank_account_id, amount, currency_code, settlement_payment_id
      INTO t FROM treasury_transfers WHERE transfer_id = NEW.transfer_id FOR UPDATE;
    IF t.tenant_id IS DISTINCT FROM NEW.tenant_id THEN
        RAISE EXCEPTION 'a transfer leg belongs to its transfer''s tenant' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.leg = 'DEBIT' THEN
        IF NEW.bank_account_id IS DISTINCT FROM t.source_bank_account_id
           OR COALESCE(t.settlement_payment_id, '') = '' OR NEW.payment_id IS DISTINCT FROM t.settlement_payment_id THEN
            RAISE EXCEPTION 'a debit leg is the paying account''s, from the payment that settled the transfer'
                USING ERRCODE = 'check_violation';
        END IF;
    ELSE
        SELECT legal_entity_id, bank_account_id, amount, currency_code, booking_date, bank_value_date INTO c
          FROM treasury_inbound_transfer_credits WHERE tenant_id = NEW.tenant_id AND settlement_id = NEW.settlement_id;
        IF NEW.bank_account_id IS DISTINCT FROM t.target_bank_account_id OR c.bank_account_id IS DISTINCT FROM NEW.bank_account_id
           OR c.amount IS DISTINCT FROM t.amount OR upper(c.currency_code) IS DISTINCT FROM upper(t.currency_code)
           OR c.booking_date IS DISTINCT FROM NEW.booking_date OR c.bank_value_date IS DISTINCT FROM NEW.value_date
           OR c.legal_entity_id IS DISTINCT FROM NEW.legal_entity_id
           OR NEW.evidence_reference IS DISTINCT FROM 'banking-inbound-settlement:' || NEW.settlement_id THEN
            RAISE EXCEPTION 'a credit leg is an inbound credit of exactly the transfer''s amount and currency into its receiving account, with that credit''s dates'
                USING ERRCODE = 'check_violation';
        END IF;
        IF EXISTS (SELECT 1 FROM treasury_inbound_transfer_credit_reversals r
                    WHERE r.tenant_id = NEW.tenant_id AND r.settlement_id = NEW.settlement_id) THEN
            RAISE EXCEPTION 'Banking reversed inbound settlement %; it evidences nothing', NEW.settlement_id
                USING ERRCODE = 'check_violation';
        END IF;
        IF EXISTS (SELECT 1 FROM treasury_transfer_leg_evidence e
                    WHERE e.tenant_id = NEW.tenant_id AND e.transfer_id = NEW.transfer_id AND e.leg = 'CREDIT'
                      AND NOT EXISTS (SELECT 1 FROM treasury_inbound_transfer_credit_reversals r
                                       WHERE r.tenant_id = e.tenant_id AND r.settlement_id = e.settlement_id)) THEN
            RAISE EXCEPTION 'the transfer''s credit leg is already evidenced by a credit Banking has not reversed'
                USING ERRCODE = 'check_violation';
        END IF;
    END IF;
    SELECT legal_entity_id INTO acct FROM bank_accounts WHERE bank_account_id = NEW.bank_account_id AND tenant_id = NEW.tenant_id;
    IF acct.legal_entity_id IS DISTINCT FROM NEW.legal_entity_id THEN
        RAISE EXCEPTION 'a transfer leg names its account''s legal entity' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guard_transfer_leg_evidence ON treasury_transfer_leg_evidence;
CREATE TRIGGER trg_guard_transfer_leg_evidence
    BEFORE INSERT ON treasury_transfer_leg_evidence
    FOR EACH ROW EXECUTE FUNCTION guard_transfer_leg_evidence();

DROP TRIGGER IF EXISTS trg_transfer_leg_evidence_immutable ON treasury_transfer_leg_evidence;
CREATE TRIGGER trg_transfer_leg_evidence_immutable
    BEFORE UPDATE OR DELETE ON treasury_transfer_leg_evidence
    FOR EACH ROW EXECUTE FUNCTION reject_transfer_evidence_change();

DROP TRIGGER IF EXISTS trg_inbound_transfer_credits_immutable ON treasury_inbound_transfer_credits;
CREATE TRIGGER trg_inbound_transfer_credits_immutable
    BEFORE UPDATE OR DELETE ON treasury_inbound_transfer_credits
    FOR EACH ROW EXECUTE FUNCTION reject_transfer_evidence_change();

DROP TRIGGER IF EXISTS trg_inbound_transfer_credit_reversals_immutable ON treasury_inbound_transfer_credit_reversals;
CREATE TRIGGER trg_inbound_transfer_credit_reversals_immutable
    BEFORE UPDATE OR DELETE ON treasury_inbound_transfer_credit_reversals
    FOR EACH ROW EXECUTE FUNCTION reject_transfer_evidence_change();

ALTER TABLE treasury_inbound_transfer_credits ENABLE ROW LEVEL SECURITY;
ALTER TABLE treasury_inbound_transfer_credits FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON treasury_inbound_transfer_credits;
CREATE POLICY tenant_isolation_policy ON treasury_inbound_transfer_credits
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

ALTER TABLE treasury_inbound_transfer_credit_reversals ENABLE ROW LEVEL SECURITY;
ALTER TABLE treasury_inbound_transfer_credit_reversals FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON treasury_inbound_transfer_credit_reversals;
CREATE POLICY tenant_isolation_policy ON treasury_inbound_transfer_credit_reversals
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

ALTER TABLE treasury_transfer_leg_evidence ENABLE ROW LEVEL SECURITY;
ALTER TABLE treasury_transfer_leg_evidence FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON treasury_transfer_leg_evidence;
CREATE POLICY tenant_isolation_policy ON treasury_transfer_leg_evidence
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
