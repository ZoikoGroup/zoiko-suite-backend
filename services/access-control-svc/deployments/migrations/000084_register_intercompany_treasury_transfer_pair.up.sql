-- Migration 000084: register the workload action enforced by intercompany-accounting-svc for treasury-svc's own
-- identity when it pairs a settled cross-entity transfer's journal without a person pressing a button (CTO directive
-- ZS-FIN-CTO-003 Q12, tracker TR-05b1). treasury-svc, calling intercompany-accounting-svc's workload port with its own
-- certificate-bound identity envelope for a tenant, may create the intercompany pair of a journal general-ledger-svc
-- says an accounting event posted under a transfer's id. It is checked on both the source and the target entity, for
-- the tenant's enrolment of treasury-svc, and is HIGH. Who holds it (the tenant's workload binding and a grant on the
-- entities) is the tenant's decision, so no role template is created here. A person keeps INTERCOMPANY_ENTRY_CREATE.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('INTERCOMPANY_TREASURY_TRANSFER_PAIR', 'LEGACY', 'HIGH', 'Enforced by intercompany-accounting-svc for treasury-svc''s workload identity: create the intercompany pair of a settled cross-entity treasury transfer''s journal (one general-ledger-svc says an accounting event posted under the transfer''s id, not a correction, the source entity''s), checked on both entities; never a manual journal''s pair')
ON CONFLICT (action_name) DO NOTHING;
