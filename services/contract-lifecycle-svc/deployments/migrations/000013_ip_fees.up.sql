-- LEG-11 IP fee tracking.
--
-- A fee is a recorded obligation to pay an IP office or agent: renewal, maintenance, annuity and filing fees. The
-- register records what is owed and when, and that it was paid; it does not move money and does not check a
-- payment with the office or a bank, so a payment is recorded against a reference and never shown as verified.
-- The facts of a fee never change. Only DUE -> PAID or DUE -> WAIVED, once; overdue is derived from the date.

CREATE TABLE IF NOT EXISTS ip_asset_fees (
    fee_id        TEXT          NOT NULL,
    tenant_id     TEXT          NOT NULL,
    asset_id      TEXT          NOT NULL,
    fee_type      TEXT          NOT NULL,
    description   TEXT          NOT NULL,
    amount        NUMERIC(18,2) NOT NULL,
    currency      TEXT          NOT NULL,
    due_date      DATE          NOT NULL,
    -- The deadline this fee belongs to (for example the renewal it pays for), when there is one.
    deadline_id   TEXT,
    status        TEXT          NOT NULL DEFAULT 'DUE',
    paid_on       DATE,
    paid_by       TEXT,
    payment_ref   TEXT,
    waived_by     TEXT,
    waived_at     TIMESTAMPTZ,
    waive_reason  TEXT,
    created_by    TEXT          NOT NULL,
    created_at    TIMESTAMPTZ   NOT NULL DEFAULT now(),
    PRIMARY KEY (fee_id, tenant_id),
    CONSTRAINT ck_ipf_type CHECK (fee_type IN ('FILING','REGISTRATION','RENEWAL','MAINTENANCE','ANNUITY','OTHER')),
    CONSTRAINT ck_ipf_amount CHECK (amount > 0),
    CONSTRAINT ck_ipf_currency CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT ck_ipf_status CHECK (status IN ('DUE','PAID','WAIVED')),
    CONSTRAINT ck_ipf_paid CHECK (status <> 'PAID' OR (paid_on IS NOT NULL AND COALESCE(paid_by,'') <> '' AND COALESCE(payment_ref,'') <> '')),
    CONSTRAINT ck_ipf_waived CHECK (status <> 'WAIVED' OR (COALESCE(waived_by,'') <> '' AND COALESCE(waive_reason,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_ipf_asset ON ip_asset_fees (tenant_id, asset_id, due_date);
CREATE INDEX IF NOT EXISTS idx_ipf_due ON ip_asset_fees (tenant_id, due_date) WHERE status = 'DUE';

CREATE OR REPLACE FUNCTION ip_fee_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ip_asset_fees is append-only: rows cannot be deleted';
    END IF;
    IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.fee_type IS DISTINCT FROM OLD.fee_type
       OR NEW.description IS DISTINCT FROM OLD.description OR NEW.amount IS DISTINCT FROM OLD.amount
       OR NEW.currency IS DISTINCT FROM OLD.currency OR NEW.due_date IS DISTINCT FROM OLD.due_date
       OR NEW.deadline_id IS DISTINCT FROM OLD.deadline_id OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
        RAISE EXCEPTION 'ip_asset_fees: what a fee is for, its amount and its date cannot be edited';
    END IF;
    IF OLD.status <> 'DUE' THEN
        RAISE EXCEPTION 'ip_asset_fees: a paid or waived fee is final';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_ip_asset_fees_guard ON ip_asset_fees;
CREATE TRIGGER trg_ip_asset_fees_guard BEFORE UPDATE OR DELETE ON ip_asset_fees
    FOR EACH ROW EXECUTE FUNCTION ip_fee_guard();

ALTER TABLE ip_asset_fees ENABLE ROW LEVEL SECURITY;
ALTER TABLE ip_asset_fees FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ip_asset_fees_tenant_isolation ON ip_asset_fees;
CREATE POLICY ip_asset_fees_tenant_isolation ON ip_asset_fees FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
