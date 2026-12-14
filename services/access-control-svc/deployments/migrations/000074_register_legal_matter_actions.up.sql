-- Migration 000074: register the actions contract-lifecycle-svc enforces for LEG-09 legal matters.
-- Classifying a matter's privilege and closing or reopening it are separate actions from ordinary updates. Requesting
-- a hold only asks retention-registry-svc to create a draft; it does not place a hold. Who holds these is a
-- role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('LEGAL_MATTER_OPEN',         'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: open a legal matter for a legal entity'),
    ('LEGAL_MATTER_UPDATE',       'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: assign counsel, add issues, deadlines, evidence links and a settlement'),
    ('LEGAL_MATTER_CLASSIFY',     'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: change a matter privilege class, which changes who may see it'),
    ('LEGAL_MATTER_HOLD_REQUEST', 'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: ask retention-registry-svc to create a draft legal hold for a matter'),
    ('LEGAL_MATTER_CLOSE',        'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: close a matter once its deadlines and holds are resolved'),
    ('LEGAL_MATTER_REOPEN',       'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: reopen a closed matter'),
    ('LEGAL_MATTER_READ',         'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: read matters the principal is permitted to see')
ON CONFLICT (action_name) DO NOTHING;
