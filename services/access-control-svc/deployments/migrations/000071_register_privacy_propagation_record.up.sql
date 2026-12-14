-- Migration 000071: register PRIVACY_PROPAGATION_RECORD, enforced by privacy-consent-svc.
-- Declaring the downstream systems a consent withdrawal must reach, and reporting what each has confirmed, is its own
-- action: the principal that withdraws consent is not the one that should vouch for a downstream system, and a downstream
-- service's principal needs to report without being able to withdraw. Risk tier is STANDARD, as for the other PRIVACY_CONSENT_*
-- actions; who holds it is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('PRIVACY_PROPAGATION_RECORD', 'LEGACY', 'STANDARD', 'Enforced by privacy-consent-svc: declare the downstream systems a consent withdrawal must reach and record each system''s confirmation or failure')
ON CONFLICT (action_name) DO NOTHING;
