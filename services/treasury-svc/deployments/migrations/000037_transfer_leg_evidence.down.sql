-- Reverting 000037 would destroy the bank evidence of transfer legs and the inbound credits (and their reversals) treasury
-- received. Refused once any is recorded; without one, the tables are dropped. Row security is lifted first so the
-- check sees every tenant's rows (the table owner runs migrations).
ALTER TABLE treasury_inbound_transfer_credits NO FORCE ROW LEVEL SECURITY;
ALTER TABLE treasury_inbound_transfer_credit_reversals NO FORCE ROW LEVEL SECURITY;
ALTER TABLE treasury_transfer_leg_evidence NO FORCE ROW LEVEL SECURITY;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_inbound_transfer_credits)
       OR EXISTS (SELECT 1 FROM treasury_inbound_transfer_credit_reversals)
       OR EXISTS (SELECT 1 FROM treasury_transfer_leg_evidence) THEN
        RAISE EXCEPTION '000037 down refused: transfer leg evidence or inbound transfer credits are recorded';
    END IF;
END $$;

DROP TABLE treasury_transfer_leg_evidence;
DROP TABLE treasury_inbound_transfer_credit_reversals;
DROP TABLE treasury_inbound_transfer_credits;
DROP FUNCTION guard_transfer_leg_evidence();
DROP FUNCTION reject_transfer_evidence_change();
