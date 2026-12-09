-- Migration 000067: register the read actions access-control-svc now enforces
-- on its reads (doc 05 §3.1; 9 Dec 2026). 000068 registers the registry's.
--
-- Until now a principal holding no role at all read this service's whole
-- catalogue (roles, bundles, permission definitions, templates, assignment
-- requests, review campaigns): the reads checked only that a caller and a
-- tenant were present. A person now
-- needs the read action; a service reading on its own account is admitted by
-- the identity gate's peer allow-list (idenv.ClassifyReader).
--
--   iam.role.read          roles, bundles, permission catalogue, templates, groups
--   iam.access_review.read access review campaigns
--
-- iam.assignment.read (000050) now also guards assignment requests, group
-- assignments and subject links here.
--
-- Templates: an access administrator and a privileged-access approver must keep
-- seeing what they act on. Versions are append-only; earlier versions stay for
-- roles instantiated from them.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('iam.role.read',          'TAXONOMY', 'STANDARD', 'Enforced by access-control-svc: read role definitions, permission bundles, the permission catalogue, role templates and groups'),
    ('iam.access_review.read', 'TAXONOMY', 'STANDARD', 'Enforced by access-control-svc: read access review campaigns and their items')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('IAM_ACCESS_ADMINISTRATOR', 3,
     ARRAY['iam.assignment.list','iam.assignment.grant','iam.assignment.revoke','iam.assignment.read','iam.role.read','iam.access_review.read'],
     'Adds iam.role.read and iam.access_review.read: reads of the catalogue and of review campaigns are now checked (000067)', 'migration:000067'),
    ('SECURITY_ACCESS_APPROVER', 2,
     ARRAY['iam.assignment.approve_privileged','iam.assignment.grant','iam.assignment.list','iam.assignment.read','iam.role.read'],
     'Adds iam.assignment.read and iam.role.read: listing the requests to approve and the roles they name are now checked (000067)', 'migration:000067')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
