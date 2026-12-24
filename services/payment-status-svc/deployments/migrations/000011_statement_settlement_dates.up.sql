-- Tracker TR-05c2 (CTO directives ZS-FIN-CTO-002 T8 "authenticate debit and credit settlement and value dates per
-- leg", ZS-FIN-CTO-003 Q18 "UTC BNK-07 status receipt date is not the accounting or bank value date").
--
-- A payment settled (or confirmed) by a bank statement line now keeps that line's dates and which line it was:
--
-- 1. payment_execution_states.settlement_booking_date / settlement_value_date / settlement_evidence_reference.
--    Set once, by the statement line that settles a payment or confirms a settled one, and never changed again
--    (trigger below). The booking date is the line's posted date; the value date is the bank's own and is NULL when
--    the bank gave none (banking-connector B17): it is never filled from the booking date. A payment settled any other
--    way (provider callback, manual confirmation) has none of them until a statement line confirms it.
-- 2. statement_payment_matches.value_date: the decided line's value date, beside its transaction_date.
--
-- New nullable columns with no default are catalog-only. The CHECK is added NOT VALID and validated after (every
-- existing row has NULLs, so it holds). Re-runnable.

ALTER TABLE payment_execution_states ADD COLUMN IF NOT EXISTS settlement_booking_date       DATE NULL;
ALTER TABLE payment_execution_states ADD COLUMN IF NOT EXISTS settlement_value_date         DATE NULL;
ALTER TABLE payment_execution_states ADD COLUMN IF NOT EXISTS settlement_evidence_reference TEXT NULL;
ALTER TABLE statement_payment_matches ADD COLUMN IF NOT EXISTS value_date DATE NULL;

-- The three are set together (the value date may stay unknown), only on a payment that is settled (or was, and has
-- since been returned), and the reference is never blank.
ALTER TABLE payment_execution_states DROP CONSTRAINT IF EXISTS payment_settlement_evidence_shape;
ALTER TABLE payment_execution_states ADD CONSTRAINT payment_settlement_evidence_shape CHECK (
    (settlement_evidence_reference IS NULL) = (settlement_booking_date IS NULL)
    AND (settlement_value_date IS NULL OR settlement_evidence_reference IS NOT NULL)
    AND (settlement_evidence_reference IS NULL OR (settlement_evidence_reference <> '' AND status IN ('SETTLED', 'RETURNED')))
) NOT VALID;
ALTER TABLE payment_execution_states VALIDATE CONSTRAINT payment_settlement_evidence_shape;

-- Once a statement line has evidenced the settlement, the evidence is the payment's for good.
CREATE OR REPLACE FUNCTION reject_settlement_evidence_rewrite() RETURNS TRIGGER AS $$
BEGIN
    IF OLD.settlement_evidence_reference IS NOT NULL AND (
        NEW.settlement_evidence_reference IS DISTINCT FROM OLD.settlement_evidence_reference
        OR NEW.settlement_booking_date IS DISTINCT FROM OLD.settlement_booking_date
        OR NEW.settlement_value_date IS DISTINCT FROM OLD.settlement_value_date)
    THEN
        RAISE EXCEPTION 'payment % settlement evidence is recorded and can never change', OLD.payment_id
            USING ERRCODE = 'ZK002';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_reject_settlement_evidence_rewrite ON payment_execution_states;
CREATE TRIGGER trg_reject_settlement_evidence_rewrite
    BEFORE UPDATE ON payment_execution_states
    FOR EACH ROW EXECUTE FUNCTION reject_settlement_evidence_rewrite();
