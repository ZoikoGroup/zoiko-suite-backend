-- Down for 000040. Refused once a TREASURY_TRANSFER mode is recorded: a mode row is the evidence of how a close was gated
-- (000039's rule). close_gate_modes is under FORCE RLS, so the count runs with row security off (otherwise the table
-- owner would see no rows and pass).
DO $$
DECLARE
    n BIGINT;
BEGIN
    ALTER TABLE close_gate_modes NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO n FROM close_gate_modes WHERE gate = 'TREASURY_TRANSFER';
    ALTER TABLE close_gate_modes FORCE ROW LEVEL SECURITY;
    IF n > 0 THEN
        RAISE EXCEPTION 'cannot roll back 000040: % TREASURY_TRANSFER close gate mode(s) are recorded', n;
    END IF;
END $$;

ALTER TABLE close_gate_modes DROP CONSTRAINT IF EXISTS close_gate_modes_gate_check;
ALTER TABLE close_gate_modes ADD CONSTRAINT close_gate_modes_gate_check
    CHECK (gate IN ('FINANCIAL_CONTROL', 'SUBLEDGER_CONTROL'));
