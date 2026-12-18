-- Migration 000082: actions esignature-integration-svc and filing-tracker-svc already enforce and that were never
-- registered, so no bundle could grant them and every route behind them refused everyone.
--
--   * SIGNATURE_OPERATOR v2 gains the everyday envelope work: create, amend, participants, attempts, evidence.
--     It still does not carry SIGNER_AUTHORITY_VALIDATE (000081).
--   * SIGNATURE_PROFILE_ADMIN holds the governed signing terms, which the operator may read but not change.
--   * FILING_REJECT is registered only; it is granted by whatever already grants the other filing actions.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('ENVELOPE_CREATE',             'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: create a signature envelope'),
    ('ENVELOPE_AMEND',              'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: replace an envelope with an amended one'),
    ('ENVELOPE_STATUS_UPDATE',      'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: update envelope status, refresh it and check its integrity'),
    ('ENVELOPE_PROFILE_BIND',       'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: bind a signature profile to an envelope'),
    ('PARTICIPANT_MANAGE',          'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: add signers and record their progress'),
    ('PARTICIPANT_READ',            'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: read the signers of an envelope'),
    ('PROVIDER_ATTEMPT_RECORD',     'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: record a call made to a signature provider'),
    ('PROVIDER_ATTEMPT_READ',       'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: read the provider attempts of an envelope'),
    ('PROVIDER_ATTEMPT_RECONCILE',  'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: resolve an attempt whose outcome is unknown'),
    ('COMPLETION_EVIDENCE_SEAL',    'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: seal the completion evidence of a signed envelope'),
    ('SIGNATURE_PROFILE_CREATE',    'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: draft a signature profile'),
    ('SIGNATURE_PROFILE_ACTIVATE',  'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: activate a signature profile, fixing its terms'),
    ('SIGNATURE_PROFILE_RETIRE',    'LEGACY', 'HIGH',     'Enforced by esignature-integration-svc: retire a signature profile'),
    ('SIGNATURE_PROFILE_READ',      'LEGACY', 'STANDARD', 'Enforced by esignature-integration-svc: read signature profiles'),
    ('FILING_REJECT',               'LEGACY', 'STANDARD', 'Enforced by filing-tracker-svc: record that the authority rejected a submission')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('SIGNATURE_PROFILE_ADMIN', 'Signature Profile Administrator',
     'Define the terms envelopes are signed under: draft, activate and retire signature profiles.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('SIGNATURE_OPERATOR', 2,
     ARRAY['ENVELOPE_SEND','ENVELOPE_VOID','SIGNED_ARTIFACT_VERIFY','ENVELOPE_AUDIT_READ','CERTIFICATE_VALIDATION_RECORD','CERTIFICATE_VALIDATION_READ',
           'ENVELOPE_CREATE','ENVELOPE_AMEND','ENVELOPE_STATUS_UPDATE','ENVELOPE_PROFILE_BIND','PARTICIPANT_MANAGE','PARTICIPANT_READ',
           'PROVIDER_ATTEMPT_RECORD','PROVIDER_ATTEMPT_READ','PROVIDER_ATTEMPT_RECONCILE','COMPLETION_EVIDENCE_READ','COMPLETION_EVIDENCE_SEAL',
           'SIGNATURE_PROFILE_READ'],
     'Adds creating envelopes, managing signers, provider attempts and completion evidence', 'migration:000082'),
    ('SIGNATURE_PROFILE_ADMIN', 1,
     ARRAY['SIGNATURE_PROFILE_CREATE','SIGNATURE_PROFILE_ACTIVATE','SIGNATURE_PROFILE_RETIRE','SIGNATURE_PROFILE_READ'],
     'Initial template', 'migration:000082')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000082'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
