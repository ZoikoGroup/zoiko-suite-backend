-- Migration 000068: register the actions financial-close-svc enforces for the period reperform grant (ACC-14, for BNK-05
-- BR-17h; CTO directive ZS-BNK05-CTO-001 D3; owner sign-off pending; the service keeps the routes off by default).
-- Issuing is the period authority's act (never the amendment's requester or approver); consuming is the service identity
-- bank-reconciliation-svc acts as. Both change what a certified period's evidence can become, so both are HIGH. No role
-- template or bundle is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('PERIOD_REPERFORM_GRANT_ISSUE',   'LEGACY', 'HIGH', 'Enforced by financial-close-svc: issue or revoke a short-lived single-use grant to reperform one certified bank reconciliation run in an open or reopened period'),
    ('PERIOD_REPERFORM_GRANT_CONSUME', 'LEGACY', 'HIGH', 'Enforced by financial-close-svc: consume a reperform grant (the service identity bank-reconciliation-svc acts as)')
ON CONFLICT (action_name) DO NOTHING;
