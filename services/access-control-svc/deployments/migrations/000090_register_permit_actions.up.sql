-- Migration 000090: register the actions filing-tracker-svc enforces for the LEG-10 permits register.
-- Revoking or surrendering a permit records the end of a right to operate and is HIGH risk; suspension and
-- reinstatement record an authority's interim act. Who holds these is a role-design decision, so no role
-- template is created here.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('PERMIT_CREATE',        'LEGACY', 'STANDARD', 'Enforced by filing-tracker-svc: add a permit or licence application to the register for a legal entity'),
    ('PERMIT_UPDATE',        'LEGACY', 'STANDARD', 'Enforced by filing-tracker-svc: record issue, renewal, conditions and evidence for a permit'),
    ('PERMIT_STATUS_CHANGE', 'LEGACY', 'STANDARD', 'Enforced by filing-tracker-svc: record a suspension by, or reinstatement from, the granting authority'),
    ('PERMIT_TERMINATE',     'LEGACY', 'HIGH',     'Enforced by filing-tracker-svc: record the revocation or surrender of a permit'),
    ('PERMIT_READ',          'LEGACY', 'STANDARD', 'Enforced by filing-tracker-svc: read the permits register, conditions and history')
ON CONFLICT (action_name) DO NOTHING;
