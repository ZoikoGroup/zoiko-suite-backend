-- Migration 000067: register the actions bank-reconciliation-svc enforces for the governed supersession of a CERTIFIED run
-- (BNK-05 BR-17h, CTO directive ZS-BNK05-CTO-001 D3; owner sign-off pending; the service keeps the feature off by default).
-- Requesting and approving an amendment of certified evidence is HIGH risk (an assignment needs independent approval).
-- Who holds them is a role-design decision for the owners, so no role template or bundle is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('BANKREC_RUN_SUPERSEDE_REQUEST', 'LEGACY', 'HIGH', 'Enforced by bank-reconciliation-svc: request the governed supersession of a CERTIFIED reconciliation run (never the run''s certifier)'),
    ('BANKREC_RUN_SUPERSEDE_APPROVE', 'LEGACY', 'HIGH', 'Enforced by bank-reconciliation-svc: approve or reject a supersession request (never the requester or the original certifier)')
ON CONFLICT (action_name) DO NOTHING;
