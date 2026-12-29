-- Migration 000076: register the transfer type register actions enforced by treasury-svc (CTO directive ZS-FIN-CTO-003
-- Q1, tracker TR-15b). Proposing a type's enablement for a legal entity (with its evidence of authority, route
-- capability, limits, mappings and legal/tax clearance) and approving, rejecting or revoking one are separate actions so
-- a role can hold one without the other; the service also refuses an approval by the proposer. An approved enablement
-- lets transfers of that type be approved and released, so approving is HIGH. Who holds them is a role-design decision,
-- so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('TREASURY_TRANSFER_TYPE_MANAGE', 'LEGACY', 'STANDARD', 'Enforced by treasury-svc: propose enabling a governed transfer type (SWEEP, INTERCOMPANY_FUNDING) for a legal entity, with its evidence; takes effect only when another principal approves'),
    ('TREASURY_TRANSFER_TYPE_APPROVE', 'LEGACY', 'HIGH', 'Enforced by treasury-svc: approve, reject or revoke a transfer type enablement; never one the approver proposed. An approved enablement lets transfers of that type be approved and released')
ON CONFLICT (action_name) DO NOTHING;
