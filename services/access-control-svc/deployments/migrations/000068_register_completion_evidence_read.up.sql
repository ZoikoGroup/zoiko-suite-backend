-- Migration 000068: register COMPLETION_EVIDENCE_READ, enforced by esignature-integration-svc.
-- It guards reading sealed completion evidence, and the contract signature-status route that contract-lifecycle-svc's
-- execution gate calls to learn whether a signing envelope bound to a contract has completed. STANDARD risk: it is a read.
-- Who holds it is a role-design decision, so no role template is created here. The service's other envelope actions
-- (ENVELOPE_CREATE, SIGNATURE_PROFILE_*, ...) are not registered by this migration.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('COMPLETION_EVIDENCE_READ', 'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: read the sealed completion evidence of an envelope and the signature status of a contract')
ON CONFLICT (action_name) DO NOTHING;
