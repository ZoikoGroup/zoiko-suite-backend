-- Migration 000074: register the restricted-cash actions enforced by treasury-svc (tracker TR-09, treasury A14/B37).
-- CTO directive ZS-FIN-CTO-002 T12: BNK-01 owns restriction records with maker-checker for additions, amendments and
-- release, and "one canonical permission" for reading restricted cash: TREASURY_RESTRICTED_CASH_READ is that permission
-- (the spec's restricted.cash.read; no second, conflicting read action is created). Reading shows pledge, reason and
-- evidence references, so it is HIGH. Proposing a restriction (or its release or attestation) and approving one are
-- separate actions so that a role can hold one without the other; the service also refuses an approval by the proposer.
-- Approving changes what cash can fund a payment, so it is HIGH. Who holds them is a role-design decision, so no role
-- template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('TREASURY_RESTRICTED_CASH_READ', 'LEGACY', 'HIGH', 'Enforced by treasury-svc: read a bank account''s restriction register (BNK-01 restricted.cash.read): pledges, holds, their evidence references and reasons'),
    ('TREASURY_RESTRICTION_MANAGE', 'LEGACY', 'STANDARD', 'Enforced by treasury-svc: propose a bank account restriction, its amendment or release, or an attestation that the account''s restrictions are completely recorded; takes effect only when another principal approves'),
    ('TREASURY_RESTRICTION_APPROVE', 'LEGACY', 'HIGH', 'Enforced by treasury-svc: approve or reject a proposed bank account restriction change; never one the approver proposed. An approved change alters the cash available to fund payments')
ON CONFLICT (action_name) DO NOTHING;
