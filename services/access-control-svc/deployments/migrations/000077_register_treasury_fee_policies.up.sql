-- Migration 000077: register the fee policy register actions enforced by treasury-svc (CTO directive ZS-FIN-CTO-003
-- Q5-Q7, tracker TR-15b). Proposing a bounded fee policy or a certified zero-fee route and approving, rejecting or
-- revoking one are separate actions so a role can hold one without the other; the service also refuses an approval by
-- the proposer. An approved policy decides how much a transfer may be debited beyond its principal, so approving is
-- HIGH. Who holds them is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('TREASURY_FEE_POLICY_MANAGE', 'LEGACY', 'STANDARD', 'Enforced by treasury-svc: propose a bounded transfer fee policy (a finite cap by entity, bank, currency, amount band and charge bearer) or a certified zero-fee route, with its evidence and contract reference; takes effect only when another principal approves'),
    ('TREASURY_FEE_POLICY_APPROVE', 'LEGACY', 'HIGH', 'Enforced by treasury-svc: approve, reject or revoke a transfer fee policy; never one the approver proposed. An approved policy bounds the fee a transfer is approved with and the cash it reserves')
ON CONFLICT (action_name) DO NOTHING;
