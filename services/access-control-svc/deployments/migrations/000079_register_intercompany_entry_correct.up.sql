-- Migration 000079: register the intercompany correction action enforced by intercompany-accounting-svc (CTO directive
-- ZS-FIN-CTO-003 Q10, tracker TR-05d2). Opening a correction of an intercompany pair is checked on the pair's source
-- entity; recording one entity's correction journal as its leg is checked on that leg's entity. A correction reduces both
-- entities' intercompany positions, so it is HIGH. Interim: treasury's own workload identity (TR-05d4) is not built yet,
-- and who holds the action is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('INTERCOMPANY_ENTRY_CORRECT', 'LEGACY', 'HIGH', 'Enforced by intercompany-accounting-svc: open an immutable correction of an intercompany pair (principal on each side, reason, evidence) and record an entity''s general-ledger correction journal as that side''s leg; never more than the pair''s uncorrected principal')
ON CONFLICT (action_name) DO NOTHING;
