-- Migration 000011 down. Refused while any statement settlement evidence or line value date is stored: dropping the
-- columns would forget bank evidence treasury-svc posts journals on. Manual rollback only.
--
-- Same posture as 000010's down: row security is turned off first, so a role that may bypass it counts every tenant's
-- rows and one that may not fails the query, which is a refusal, never a silent pass on an empty view.
SET LOCAL row_security = off;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM payment_execution_states WHERE settlement_evidence_reference IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back 000011: a payment carries statement settlement evidence';
    END IF;
    IF EXISTS (SELECT 1 FROM statement_payment_matches WHERE value_date IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back 000011: a statement match carries a bank value date';
    END IF;
END $$;

DROP TRIGGER IF EXISTS trg_reject_settlement_evidence_rewrite ON payment_execution_states;
DROP FUNCTION IF EXISTS reject_settlement_evidence_rewrite();
ALTER TABLE payment_execution_states DROP CONSTRAINT IF EXISTS payment_settlement_evidence_shape;
ALTER TABLE statement_payment_matches DROP COLUMN IF EXISTS value_date;
ALTER TABLE payment_execution_states DROP COLUMN IF EXISTS settlement_evidence_reference;
ALTER TABLE payment_execution_states DROP COLUMN IF EXISTS settlement_value_date;
ALTER TABLE payment_execution_states DROP COLUMN IF EXISTS settlement_booking_date;
