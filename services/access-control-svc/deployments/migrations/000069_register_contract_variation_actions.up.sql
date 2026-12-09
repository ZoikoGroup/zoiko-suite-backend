-- Migration 000069: register the actions contract-lifecycle-svc enforces for contract variations.
-- A variation is a proposed change to an effective contract (title, description, counterparty name, total value). It is
-- proposed, then approved or rejected by a principal other than the proposer (checked in the service), and only then applied.
-- Proposing and deciding are separate actions so they can be held by different roles. Applying a variation uses the existing
-- CONTRACT_AMEND action. Risk tier is STANDARD, as for the other CONTRACT_* actions; who holds them is a role-design decision,
-- so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CONTRACT_VARIATION_PROPOSE', 'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: propose a change to an effective contract (a variation), which changes nothing until it is approved and applied'),
    ('CONTRACT_VARIATION_DECIDE',  'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: approve or reject a proposed contract variation; the decider cannot be the principal who proposed it')
ON CONFLICT (action_name) DO NOTHING;
