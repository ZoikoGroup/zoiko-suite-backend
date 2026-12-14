-- Migration 000067: register the actions contract-lifecycle-svc enforces for the contract execution gate.
-- Recording a contract's execution now requires that the named signatory holds CONTRACT_SIGN (and any monetary authority limit
-- that applies to the contract value), and that every deviation raised against the contract has been cleared. Raising and
-- clearing a deviation are separate actions so that the person who clears is not the person who raised (checked in the service).
-- Risk tier is STANDARD, as for the other CONTRACT_* actions; raising CONTRACT_SIGN to HIGH (independent approval to assign) is
-- the IAM policy owner's decision. Who holds them is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CONTRACT_SIGN',            'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: the named signatory of a contract holds authority to sign it, checked with the contract value against any authority limit before execution is recorded'),
    ('CONTRACT_DEVIATION_RAISE', 'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: record a deviation from standard clause language against a contract, which blocks execution until cleared'),
    ('CONTRACT_DEVIATION_CLEAR', 'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: clear or reject a deviation raised against a contract; the clearer cannot be the principal who raised it')
ON CONFLICT (action_name) DO NOTHING;
