-- Migration 000082: register the workload action enforced by intercompany-accounting-svc for treasury-svc's own
-- identity (CTO directive ZS-FIN-CTO-003 Q12, tracker TR-05d4b). treasury-svc, calling intercompany-accounting-svc's
-- workload port with its own certificate-bound identity envelope for a tenant, may open a correction of an
-- intercompany pair under its own correction refs (treasury-return:<return_id>) and record that correction's legs,
-- naming the person accountable for each. It is checked on the pair's source entity to open and on the leg's entity
-- to record a leg, for the tenant's enrolment of treasury-svc, and is HIGH. Who holds it (the tenant's workload binding
-- and a grant on the entities) is the tenant's decision, so no role template is created here. A person keeps
-- INTERCOMPANY_ENTRY_CORRECT.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('INTERCOMPANY_TREASURY_RETURN_CORRECT', 'LEGACY', 'HIGH', 'Enforced by intercompany-accounting-svc for treasury-svc''s workload identity: open the paired intercompany correction of a verified treasury transfer return (correction_ref treasury-return:<return_id>) and record its legs once general-ledger-svc has posted each entity''s linked correction, the accountable person named apart from the workload')
ON CONFLICT (action_name) DO NOTHING;
