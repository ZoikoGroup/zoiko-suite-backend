-- Migration 000031: the linked return aggregate of a completed treasury transfer (tracker TR-05e; CTO directive
-- ZS-FIN-CTO-002 T10: "Preserve COMPLETED as immutable original lifecycle; create linked return aggregate with proposed
-- states REPORTED, VERIFIED, CORRECTION_PENDING, RECONCILED or DISPUTED ... residual ... Quarantine contradictory
-- events").
--
-- BNK-07 (payment-status-svc) reports that the settled payment was RETURNED; it carries no amount, value date or reason.
-- The return is recorded REPORTED, linked to the transfer and to the event that reported it. A person records the
-- evidence (amount, currency, value date, reference, reason); someone else verifies it. The transfer itself stays
-- COMPLETED: its net economic position is the amount less its verified returns, derived on read.
CREATE TABLE treasury_transfer_returns (
    return_id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id               VARCHAR(255) NOT NULL,
    legal_entity_id         VARCHAR(255) NOT NULL,
    transfer_id             UUID NOT NULL REFERENCES treasury_transfers (transfer_id),
    payment_id              TEXT NOT NULL,
    payment_generation      INT NOT NULL,
    status                  VARCHAR(20) NOT NULL DEFAULT 'REPORTED',
    -- What BNK-07 reported, and the event that carried it.
    reported_payment_status VARCHAR(20) NOT NULL,
    finality_source         TEXT NOT NULL DEFAULT '',
    source_event_id         TEXT NOT NULL,
    source_payload_hash     TEXT NOT NULL,
    reported_at             TIMESTAMPTZ NOT NULL,
    -- The evidence, recorded by a person.
    returned_amount         NUMERIC(20, 4),
    currency_code           VARCHAR(3),
    value_date              DATE,
    evidence_ref            VARCHAR(255),
    reason                  TEXT,
    evidence_version        INT NOT NULL DEFAULT 0,
    evidence_recorded_by    VARCHAR(128),
    evidence_recorded_at    TIMESTAMPTZ,
    -- Verification by someone else, and the residual it left.
    verified_by             VARCHAR(128),
    verified_at             TIMESTAMPTZ,
    residual                NUMERIC(20, 4),
    dispute_reason          TEXT,
    disputed_by             VARCHAR(128),
    disputed_at             TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- BNK-07 reports a payment's return once: a redelivery finds this row.
    CONSTRAINT transfer_return_one_per_payment UNIQUE (tenant_id, payment_id),
    CONSTRAINT transfer_return_status_known CHECK (status IN ('REPORTED', 'VERIFIED', 'CORRECTION_PENDING', 'RECONCILED', 'DISPUTED')),
    CONSTRAINT transfer_return_reported_by_bank CHECK (reported_payment_status = 'RETURNED' AND btrim(source_event_id) <> '' AND btrim(payment_id) <> ''),
    CONSTRAINT transfer_return_evidence_whole CHECK (
        (evidence_version = 0 AND returned_amount IS NULL AND currency_code IS NULL AND value_date IS NULL AND evidence_ref IS NULL
            AND reason IS NULL AND evidence_recorded_by IS NULL AND evidence_recorded_at IS NULL)
        OR (evidence_version >= 1 AND returned_amount > 0 AND currency_code IS NOT NULL AND value_date IS NOT NULL
            AND btrim(evidence_ref) <> '' AND btrim(reason) <> '' AND btrim(evidence_recorded_by) <> '' AND evidence_recorded_at IS NOT NULL)),
    -- A verified return names its verifier, who is not its recorder, and the residual it left.
    CONSTRAINT transfer_return_verified CHECK (
        (status IN ('REPORTED') AND verified_by IS NULL AND verified_at IS NULL AND residual IS NULL)
        OR (status = 'DISPUTED' AND (verified_by IS NULL) = (verified_at IS NULL) AND (verified_by IS NULL) = (residual IS NULL))
        OR (status IN ('VERIFIED', 'CORRECTION_PENDING', 'RECONCILED') AND evidence_version >= 1
            AND btrim(verified_by) <> '' AND verified_at IS NOT NULL AND residual IS NOT NULL)),
    CONSTRAINT transfer_return_independent_verifier CHECK (verified_by IS NULL OR verified_by <> evidence_recorded_by),
    CONSTRAINT transfer_return_no_negative_residual CHECK (residual IS NULL OR residual >= 0),
    CONSTRAINT transfer_return_disputed CHECK (
        (status = 'DISPUTED') = (dispute_reason IS NOT NULL)
        AND (dispute_reason IS NULL OR (btrim(dispute_reason) <> '' AND btrim(disputed_by) <> '' AND disputed_at IS NOT NULL))
        AND (dispute_reason IS NOT NULL OR (disputed_by IS NULL AND disputed_at IS NULL)))
);

CREATE INDEX idx_transfer_returns_transfer ON treasury_transfer_returns (tenant_id, transfer_id);
CREATE INDEX idx_transfer_returns_open ON treasury_transfer_returns (tenant_id, status) WHERE status IN ('REPORTED', 'VERIFIED', 'CORRECTION_PENDING');

-- The rules hold for any writer.
CREATE FUNCTION guard_treasury_transfer_return() RETURNS TRIGGER AS $$
DECLARE
    t RECORD;
    entity VARCHAR(255);
    counted NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'treasury_transfer_returns rows are never deleted';
    END IF;
    -- Lock the transfer: verifications of one transfer's returns are serialised, so their sum cannot pass its amount.
    SELECT tenant_id, status, amount, currency_code, settlement_payment_id, payment_generation, source_bank_account_id INTO t
      FROM treasury_transfers WHERE transfer_id = NEW.transfer_id FOR UPDATE;
    IF TG_OP = 'INSERT' THEN
        SELECT legal_entity_id INTO entity FROM bank_accounts WHERE bank_account_id = t.source_bank_account_id AND tenant_id = t.tenant_id;
        IF t.tenant_id IS DISTINCT FROM NEW.tenant_id OR entity IS DISTINCT FROM NEW.legal_entity_id THEN
            RAISE EXCEPTION 'a transfer return belongs to its transfer''s tenant and paying entity';
        END IF;
        IF t.status <> 'COMPLETED' THEN
            RAISE EXCEPTION 'only a COMPLETED transfer has a return aggregate (transfer is %)', t.status;
        END IF;
        IF t.settlement_payment_id = '' OR NEW.payment_id <> t.settlement_payment_id OR NEW.payment_generation <> t.payment_generation THEN
            RAISE EXCEPTION 'a transfer return is of the payment that settled the transfer';
        END IF;
        IF NEW.status <> 'REPORTED' OR NEW.evidence_version <> 0 THEN
            RAISE EXCEPTION 'a transfer return starts REPORTED without evidence';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.return_id, NEW.tenant_id, NEW.legal_entity_id, NEW.transfer_id, NEW.payment_id, NEW.payment_generation,
        NEW.reported_payment_status, NEW.finality_source, NEW.source_event_id, NEW.source_payload_hash, NEW.reported_at, NEW.created_at)
       IS DISTINCT FROM
       (OLD.return_id, OLD.tenant_id, OLD.legal_entity_id, OLD.transfer_id, OLD.payment_id, OLD.payment_generation,
        OLD.reported_payment_status, OLD.finality_source, OLD.source_event_id, OLD.source_payload_hash, OLD.reported_at, OLD.created_at) THEN
        RAISE EXCEPTION 'what BNK-07 reported about a transfer return never changes';
    END IF;
    IF NOT (
        NEW.status = OLD.status
        OR (OLD.status = 'REPORTED' AND NEW.status IN ('VERIFIED', 'DISPUTED'))
        OR (OLD.status = 'VERIFIED' AND NEW.status IN ('CORRECTION_PENDING', 'RECONCILED', 'DISPUTED'))
        OR (OLD.status = 'CORRECTION_PENDING' AND NEW.status = 'RECONCILED')) THEN
        RAISE EXCEPTION 'a transfer return cannot go from % to %', OLD.status, NEW.status;
    END IF;
    IF OLD.status IN ('RECONCILED', 'DISPUTED') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'transfer return % is % and can no longer change', OLD.return_id, OLD.status;
    END IF;
    IF (NEW.returned_amount, NEW.currency_code, NEW.value_date, NEW.evidence_ref, NEW.reason, NEW.evidence_version,
        NEW.evidence_recorded_by, NEW.evidence_recorded_at)
       IS DISTINCT FROM
       (OLD.returned_amount, OLD.currency_code, OLD.value_date, OLD.evidence_ref, OLD.reason, OLD.evidence_version,
        OLD.evidence_recorded_by, OLD.evidence_recorded_at) THEN
        IF OLD.status <> 'REPORTED' OR NEW.status <> 'REPORTED' OR NEW.evidence_version <> OLD.evidence_version + 1 THEN
            RAISE EXCEPTION 'a return''s evidence is recorded only while REPORTED, by raising its version by one';
        END IF;
        IF NEW.currency_code IS DISTINCT FROM t.currency_code THEN
            RAISE EXCEPTION 'a return is recorded in its transfer''s currency';
        END IF;
    END IF;
    IF (NEW.verified_by, NEW.verified_at, NEW.residual) IS DISTINCT FROM (OLD.verified_by, OLD.verified_at, OLD.residual)
       AND NOT (OLD.status = 'REPORTED' AND NEW.status = 'VERIFIED') THEN
        RAISE EXCEPTION 'a return''s verification is recorded once, when it is verified';
    END IF;
    IF OLD.status = 'REPORTED' AND NEW.status = 'VERIFIED' THEN
        SELECT COALESCE(sum(returned_amount), 0) INTO counted FROM treasury_transfer_returns
         WHERE transfer_id = NEW.transfer_id AND return_id <> NEW.return_id
           AND status IN ('VERIFIED', 'CORRECTION_PENDING', 'RECONCILED');
        IF NEW.residual IS DISTINCT FROM t.amount - counted - NEW.returned_amount THEN
            RAISE EXCEPTION 'a verified return''s residual is the transfer amount less every verified return'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_return_residual_derived';
        END IF;
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_treasury_transfer_return
    BEFORE INSERT OR UPDATE OR DELETE ON treasury_transfer_returns
    FOR EACH ROW EXECUTE FUNCTION guard_treasury_transfer_return();

ALTER TABLE treasury_transfer_returns ENABLE ROW LEVEL SECURITY;
ALTER TABLE treasury_transfer_returns FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON treasury_transfer_returns
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
