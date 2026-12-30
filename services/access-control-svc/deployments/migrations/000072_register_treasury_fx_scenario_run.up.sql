-- Migration 000072: register TREASURY_FX_SCENARIO_RUN, enforced by treasury-svc (tracker TR-10, treasury A33).
-- ZS-SVC-E-001 BNK-10 names its own permission for running an FX scenario: "fx.exposure.read; fx.exposure.calculate;
-- fx.exposure.publish; fx.scenario.run". treasury-svc checked the positions view permission instead, so anyone who could
-- read a position could run scenarios. Risk tier is STANDARD, as for the other TREASURY_FX_* actions: a scenario is analysis
-- only and is never persisted or executed. Who holds it is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('TREASURY_FX_SCENARIO_RUN', 'LEGACY', 'STANDARD', 'Enforced by treasury-svc: run a hypothetical FX scenario against an entity''s exposure (BNK-10 fx.scenario.run); analysis only, never executed')
ON CONFLICT (action_name) DO NOTHING;
