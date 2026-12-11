-- Migration 000072: the support agent permission and role template (11 Dec 2026).
--
-- identity-context-svc self-service support: a person asks for help from their
-- own account page and picks a helper, who must hold this action. Once an
-- administrator approves, the helper may READ that one person's identity
-- records under their own name, tagged with the grant (authorization-svc
-- support session, 000049 there). The action itself grants no data access: it
-- only makes a principal choosable as a helper.
--
--   IDENTITY_SUPPORT_SESSION_WORK  HIGH: being a support agent. The access a
--                                  grant gives is approved per request, but a
--                                  holder can be granted reads of people's
--                                  identity records, so an assignment needs
--                                  independent approval.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('IDENTITY_SUPPORT_SESSION_WORK', 'LEGACY', 'HIGH', 'Enforced by identity-context-svc: may be chosen as the helper on a self-service support request (each grant is approved separately)')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('SUPPORT_AGENT', 'Support Agent',
     'Can be asked for help. Reads one person''s identity records only under an approved support request from that person, for its window.',
     'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('SUPPORT_AGENT', 1, ARRAY['IDENTITY_SUPPORT_SESSION_WORK'],
     'Support agent: choosable as a helper on self-service support requests', 'migration:000072')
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
