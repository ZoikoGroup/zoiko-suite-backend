-- Migration 000080: register the transfer return correction action enforced by treasury-svc (CTO directive
-- ZS-FIN-CTO-003 Q8-Q11, tracker TR-05d3). Running the correction of a verified transfer return posts a linked
-- general-ledger correction in the paying entity and opens the paired intercompany correction, so it is checked on the
-- paying entity and is HIGH. Interim: the person who runs it is the principal forwarded to general-ledger-svc and
-- intercompany-accounting-svc (who also need POSTING_EXECUTE and INTERCOMPANY_ENTRY_CORRECT there) until treasury's
-- workload identity (Q12, TR-05d4) replaces it; who holds the action is a role-design decision, so no role template is
-- created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('TREASURY_RETURN_CORRECT', 'LEGACY', 'HIGH', 'Enforced by treasury-svc: correct a verified treasury transfer return - post the linked general-ledger correction of the transfer''s journal in the paying entity (cash by the net amount credited, a payer-borne withheld fee to its own mapping, the intercompany receivable by the gross) and open the paired intercompany correction with its source leg; anything that stops it leaves the return CORRECTION_PENDING')
ON CONFLICT (action_name) DO NOTHING;
