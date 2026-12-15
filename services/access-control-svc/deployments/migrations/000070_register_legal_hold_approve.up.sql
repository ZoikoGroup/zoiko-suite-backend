-- Migration 000070: register LEGAL_HOLD_APPROVE, enforced by retention-registry-svc.
-- A legal hold raised as a draft is submitted and then approved before it protects anything. Approval is its own action so it
-- can be held by a different role from the one that raises holds; the service also refuses an approver who created or submitted
-- the hold. Risk tier is STANDARD, as for the other LEGAL_HOLD_* actions; who holds it is a role-design decision, so no role
-- template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('LEGAL_HOLD_APPROVE', 'LEGACY', 'STANDARD', 'Enforced by retention-registry-svc: approve a submitted legal hold so it starts protecting records; the approver cannot be the principal who created or submitted it')
ON CONFLICT (action_name) DO NOTHING;
