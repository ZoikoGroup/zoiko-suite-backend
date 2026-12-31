-- Migration 000089: register the actions contract-lifecycle-svc enforces for the LEG-11 IP register.
-- Assigning an asset out and abandoning it are disposals of an asset and are HIGH risk. Who holds these is a
-- role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('IP_ASSET_CREATE',   'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: add an IP asset to the register for a legal entity'),
    ('IP_ASSET_UPDATE',   'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: record registration, deadlines, licences and evidence for an IP asset'),
    ('IP_ASSET_DISPOSE',  'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: assign an IP asset to another party or abandon it'),
    ('IP_ASSET_READ',     'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: read the IP register, its deadlines, licences and history')
ON CONFLICT (action_name) DO NOTHING;
