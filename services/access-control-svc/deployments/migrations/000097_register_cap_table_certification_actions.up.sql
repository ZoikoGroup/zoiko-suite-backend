-- Migration 000097: PROPOSED cap-table certification actions (design: LEGAL_L20_CAP_TABLE_CERTIFICATION_DESIGN.md, section 3.3).
-- Deny-by-default: nothing is granted to any existing role, bundle or principal. OWNERSHIP_SNAPSHOT_CERTIFY (the maker's action) does not confer
-- either of these.
--
-- RISK TIERS BELOW ARE SUGGESTIONS ONLY. IAM has not reviewed them; IAM may re-tier either action (design OQ-10).
--   CAP_TABLE_CERTIFICATION_APPROVE   CRITICAL (suggested)  checker: approve or reject a submitted certification
--   CAP_TABLE_CERTIFICATION_REVOKE    HIGH     (suggested)  revoke a certification (only reduces reliance; no second person)
-- One template per duty, so the checker and the revoker never share a template.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CAP_TABLE_CERTIFICATION_APPROVE', 'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Enforced by corporate-actions-svc: approve or reject a submitted cap-table certification; the checker must differ from the maker. Not conferred by OWNERSHIP_SNAPSHOT_CERTIFY'),
    ('CAP_TABLE_CERTIFICATION_REVOKE',  'LEGACY', 'HIGH',     'PROPOSED, not IAM-reviewed (tier is a suggestion). Enforced by corporate-actions-svc: revoke a cap-table certification with a mandatory reason. Not conferred by approve')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('CAP_TABLE_CERTIFIER_ROLE',             'Cap Table Certifier',         'Approve or reject a submitted cap-table certification. Holds nothing else.', 'LEGAL_ENTITY', FALSE),
    ('CAP_TABLE_CERTIFICATION_REVOKER_ROLE', 'Cap Table Certification Revoker', 'Revoke a cap-table certification. Holds nothing else.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('CAP_TABLE_CERTIFIER_ROLE',             1, ARRAY['CAP_TABLE_CERTIFICATION_APPROVE'], 'Initial template', 'migration:000097'),
    ('CAP_TABLE_CERTIFICATION_REVOKER_ROLE', 1, ARRAY['CAP_TABLE_CERTIFICATION_REVOKE'],  'Initial template', 'migration:000097')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000097'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
