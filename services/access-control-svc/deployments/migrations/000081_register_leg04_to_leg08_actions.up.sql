-- Migration 000081: actions enforced by board-resolutions-svc (LEG-04 lifecycle), contract-lifecycle-svc (LEG-05
-- completion) and esignature-integration-svc (LEG-08 governance), and the templates that grant them.
--
-- Separation of duties is kept by giving each duty its own template, so a tenant can assign them to different people:
--   * resolutions: the administrator prepares (propose, amend text); the authoriser decides (approve minutes, execute, archive).
--   * contracts: governance officer novates, archives, invalidates approvals and decides reviews; policy admin manages review policy.
--   * signatures: the operator sends, voids, verifies and records certificate validation; signer authority is validated by a
--     different template, because the service refuses the principal who added a signer validating that signer.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('RESOLUTION_PROPOSE',            'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: move a draft resolution to proposed'),
    ('RESOLUTION_AMEND_TEXT',         'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: change the text of an open resolution; every vote already cast is voided'),
    ('RESOLUTION_MINUTES_APPROVE',    'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: approve the minutes of a decided resolution; never the drafter'),
    ('RESOLUTION_EXECUTE',            'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: execute a passed resolution; emits authorization evidence only; never the drafter'),
    ('RESOLUTION_ARCHIVE',            'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: archive a resolution; a reason is required'),
    ('CONTRACT_NOVATE',               'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: assign or novate a contract to a new party'),
    ('CONTRACT_ARCHIVE',              'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: archive a contract'),
    ('CONTRACT_APPROVAL_INVALIDATE',  'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: invalidate an approval after a protected change'),
    ('CONTRACT_REVIEW_DECIDE',        'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: decide a policy-triggered finance, tax, security, privacy or procurement review'),
    ('CONTRACT_REVIEW_POLICY_MANAGE', 'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: create or retire a contract review policy'),
    ('ENVELOPE_SEND',                 'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: send a bound signature envelope to its signers'),
    ('ENVELOPE_VOID',                 'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: void an envelope; a reason is required'),
    ('SIGNED_ARTIFACT_VERIFY',        'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: verify a signed artifact against its sealed hash'),
    ('ENVELOPE_AUDIT_READ',           'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: read the envelope audit trail and governance state'),
    ('CERTIFICATE_VALIDATION_RECORD', 'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: record a certificate validation with its evidence'),
    ('CERTIFICATE_VALIDATION_READ',   'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: read certificate validation records'),
    ('SIGNER_AUTHORITY_VALIDATE',     'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: validate a signer''s authority; never by the principal who added the signer')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('RESOLUTION_ADMINISTRATOR', 'Resolution Administrator',
     'Prepare resolutions: move drafts to proposed and amend the text of an open resolution. Cannot approve minutes or execute.', 'LEGAL_ENTITY', FALSE),
    ('RESOLUTION_AUTHORISER', 'Resolution Authoriser',
     'Decide on resolutions: approve minutes, execute a passed resolution and archive. Cannot propose or amend text.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_GOVERNANCE_OFFICER', 'Contract Governance Officer',
     'Novate and archive contracts, invalidate approvals after protected changes and decide policy-triggered reviews.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_REVIEW_POLICY_ADMIN', 'Contract Review Policy Administrator',
     'Define which contract types and risk levels need finance, tax, security, privacy or procurement review.', 'LEGAL_ENTITY', FALSE),
    ('SIGNATURE_OPERATOR', 'Signature Operator',
     'Send and void envelopes, verify signed artifacts and record certificate validation. Cannot validate signer authority.', 'LEGAL_ENTITY', FALSE),
    ('SIGNER_AUTHORITY_VALIDATOR', 'Signer Authority Validator',
     'Validate that a signer holds signing authority. Kept apart from the operator so the principal who adds a signer cannot validate it.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('RESOLUTION_ADMINISTRATOR', 1, ARRAY['RESOLUTION_PROPOSE','RESOLUTION_AMEND_TEXT'], 'Initial template', 'migration:000081'),
    ('RESOLUTION_AUTHORISER', 1, ARRAY['RESOLUTION_MINUTES_APPROVE','RESOLUTION_EXECUTE','RESOLUTION_ARCHIVE'], 'Initial template', 'migration:000081'),
    ('CONTRACT_GOVERNANCE_OFFICER', 1, ARRAY['CONTRACT_NOVATE','CONTRACT_ARCHIVE','CONTRACT_APPROVAL_INVALIDATE','CONTRACT_REVIEW_DECIDE'], 'Initial template', 'migration:000081'),
    ('CONTRACT_REVIEW_POLICY_ADMIN', 1, ARRAY['CONTRACT_REVIEW_POLICY_MANAGE'], 'Initial template', 'migration:000081'),
    ('SIGNATURE_OPERATOR', 1, ARRAY['ENVELOPE_SEND','ENVELOPE_VOID','SIGNED_ARTIFACT_VERIFY','ENVELOPE_AUDIT_READ','CERTIFICATE_VALIDATION_RECORD','CERTIFICATE_VALIDATION_READ'], 'Initial template', 'migration:000081'),
    ('SIGNER_AUTHORITY_VALIDATOR', 1, ARRAY['SIGNER_AUTHORITY_VALIDATE'], 'Initial template', 'migration:000081')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000081'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
