-- Migration 000087: register the actions corporate-actions-svc enforces for the LEG-02 director / officer register.
-- An appointment is proposed, approved by a principal other than the proposer (checked in the service), then recorded
-- with the officer's consent. Resignation and removal are separate actions because removal is a governance act and
-- resignation is a recorded fact. Recording an appointment records a statutory office; it does not create an IAM role
-- or grant application access. Who holds these is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('OFFICER_APPOINTMENT_PROPOSE', 'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: propose a director or officer appointment for a legal entity'),
    ('OFFICER_APPOINTMENT_APPROVE', 'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: approve a proposed appointment; the approver cannot be the proposer'),
    ('OFFICER_APPOINTMENT_RECORD',  'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: record an approved appointment as made, with the officer consent evidence'),
    ('OFFICER_RESIGNATION_RECORD',  'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: record an officer resignation and its evidence'),
    ('OFFICER_REMOVE',              'LEGACY', 'HIGH',     'Enforced by corporate-actions-svc: record the removal of an officer under a passed resolution'),
    ('OFFICER_FILING_RECORD',       'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: record a registry filing receipt for an appointment or cessation'),
    ('OFFICER_REGISTER_READ',       'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: read officer appointments, the board as of a date, and appointment evidence')
ON CONFLICT (action_name) DO NOTHING;
