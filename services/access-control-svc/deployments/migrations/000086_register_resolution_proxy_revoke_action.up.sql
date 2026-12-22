-- Migration 000086: RESOLUTION_PROXY_REVOKE, enforced by board-resolutions-svc (revoke a proxy delegation, Round 2
-- directive Q6(b)). Registered deny-by-default: nothing is granted to any existing role, bundle or principal. It has
-- its own template so the person who records a proxy and the person who verifies one do not silently also hold the
-- power to revoke it.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('RESOLUTION_PROXY_REVOKE', 'LEGACY', 'HIGH', 'Enforced by board-resolutions-svc: revoke a proxy delegation from now on; ballots already cast are kept')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('RESOLUTION_PROXY_REVOKER', 'Resolution Proxy Revoker', 'Revoke proxy delegations. Cannot record or verify them.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('RESOLUTION_PROXY_REVOKER', 1, ARRAY['RESOLUTION_PROXY_REVOKE'], 'Initial template', 'migration:000086')
ON CONFLICT (template_code, template_version) DO NOTHING;
