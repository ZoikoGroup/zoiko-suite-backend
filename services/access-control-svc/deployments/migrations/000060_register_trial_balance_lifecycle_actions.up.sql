-- Migration 000060: register the ACC-15 trial-balance actions general-ledger-svc now enforces.
-- GL_TRIAL_BALANCE_VALIDATE reconciles a compiled dataset to the ledger at its watermark, records the result and can
-- supersede the scope's earlier validated dataset; a close and an ACC-16 snapshot certify only a validated one.
-- GL_TRIAL_BALANCE_EXPORT takes a whole dataset out of the system as CSV; ACC-15 makes export its own permission,
-- not implied by viewing (negative path "unauthorized export"), so it is HIGH. Who holds them is a role-design
-- decision, so no role template is created.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('GL_TRIAL_BALANCE_VALIDATE', 'LEGACY', 'STANDARD', 'Enforced by general-ledger-svc: validate a trial balance dataset against the ledger at its watermark (records the reconciliation; supersedes the earlier validated dataset of its scope)'),
    ('GL_TRIAL_BALANCE_EXPORT',   'LEGACY', 'HIGH',     'Enforced by general-ledger-svc: export a trial balance dataset (CSV); not implied by GL_TRIAL_BALANCE_VIEW')
ON CONFLICT (action_name) DO NOTHING;
