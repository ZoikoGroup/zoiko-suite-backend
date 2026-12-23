-- Migration 000088: actions enforced by contract-lifecycle-svc for IP review pack constraints (Round 2 directive Q5(a)).
-- A pack constraint is the floor a certified mandatory pack puts under a tenant's review cadence. Registered deny-by-default:
-- nothing is granted to any existing role, bundle or principal. Maker-checker is kept by giving each duty its own template:
-- AUTHOR (draft) vs CERTIFIER (certify, retire).
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR',  'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: draft a pack constraint on IP review (a maximum interval or required anchor from a certified pack)'),
    ('IP_REVIEW_PACK_CONSTRAINT_CERTIFY', 'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: certify a pack constraint on IP review; the certifier must differ from the author'),
    ('IP_REVIEW_PACK_CONSTRAINT_RETIRE',  'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: retire a pack constraint on IP review')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR_ROLE',    'IP Review Pack Constraint Author',    'Draft IP review pack constraints. Cannot certify or retire them.', 'LEGAL_ENTITY', FALSE),
    ('IP_REVIEW_PACK_CONSTRAINT_CERTIFIER_ROLE', 'IP Review Pack Constraint Certifier', 'Certify and retire IP review pack constraints. Cannot draft them.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR_ROLE', 1, ARRAY['IP_REVIEW_PACK_CONSTRAINT_AUTHOR'], 'Initial template', 'migration:000088'),
    ('IP_REVIEW_PACK_CONSTRAINT_CERTIFIER_ROLE', 1, ARRAY['IP_REVIEW_PACK_CONSTRAINT_CERTIFY','IP_REVIEW_PACK_CONSTRAINT_RETIRE'], 'Initial template', 'migration:000088')
ON CONFLICT (template_code, template_version) DO NOTHING;
