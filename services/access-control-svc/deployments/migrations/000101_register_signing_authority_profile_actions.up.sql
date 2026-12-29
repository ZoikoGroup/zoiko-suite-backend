-- Migration 000101: actions enforced by contract-lifecycle-svc for signing authority profiles (Round 2 directive Q7).
-- Registered deny-by-default: nothing is granted to any existing role, bundle or principal. Maker-checker is kept by
-- giving each duty its own template: AUTHOR (draft) vs APPROVER (approve, retire).
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('SIGNING_AUTHORITY_PROFILE_AUTHOR',  'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: draft a signing authority profile (who may sign what, up to which limit)'),
    ('SIGNING_AUTHORITY_PROFILE_APPROVE', 'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: approve a signing authority profile; the approver must differ from the author'),
    ('SIGNING_AUTHORITY_PROFILE_RETIRE',  'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: retire a signing authority profile')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('SIGNING_AUTHORITY_PROFILE_AUTHOR_ROLE',   'Signing Authority Profile Author',   'Draft signing authority profiles. Cannot approve or retire them.', 'LEGAL_ENTITY', FALSE),
    ('SIGNING_AUTHORITY_PROFILE_APPROVER_ROLE', 'Signing Authority Profile Approver', 'Approve and retire signing authority profiles. Cannot draft them.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('SIGNING_AUTHORITY_PROFILE_AUTHOR_ROLE', 1, ARRAY['SIGNING_AUTHORITY_PROFILE_AUTHOR'], 'Initial template', 'migration:000101'),
    ('SIGNING_AUTHORITY_PROFILE_APPROVER_ROLE', 1, ARRAY['SIGNING_AUTHORITY_PROFILE_APPROVE','SIGNING_AUTHORITY_PROFILE_RETIRE'], 'Initial template', 'migration:000101')
ON CONFLICT (template_code, template_version) DO NOTHING;
