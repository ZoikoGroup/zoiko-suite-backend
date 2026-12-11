-- Migration 000072 down. Refused while a role was made from the template or a
-- bundle still names the action.
DO $$
DECLARE
    v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used
      FROM role_definitions WHERE template_code = 'SUPPORT_AGENT';
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000072 down refused: roles were made from: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a = 'IDENTITY_SUPPORT_SESSION_WORK';
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000072 down refused: still granted by a bundle: %', v_used;
    END IF;
END
$$;

ALTER TABLE role_template_versions DISABLE TRIGGER role_template_versions_no_update;
DELETE FROM role_template_versions
 WHERE template_code = 'SUPPORT_AGENT' AND published_by = 'migration:000072';
ALTER TABLE role_template_versions ENABLE TRIGGER role_template_versions_no_update;

DELETE FROM role_templates WHERE template_code = 'SUPPORT_AGENT';
DELETE FROM permission_definitions
 WHERE action_name = 'IDENTITY_SUPPORT_SESSION_WORK'
   AND description LIKE 'Enforced by identity-context-svc%';
