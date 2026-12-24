-- Migration 000096 down. Refused while a bundle or a role instantiated from the templates still depends on the actions.
DO $$
DECLARE v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a LIKE 'CONTAINMENT\_TENANT\_WIDE\_%'
       AND COALESCE(b.template_code, '') NOT LIKE 'CONTAINMENT\_TENANT\_WIDE\_%\_ROLE';
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000096 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used FROM role_definitions
     WHERE template_code LIKE 'CONTAINMENT\_TENANT\_WIDE\_%\_ROLE';
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000096 down refused: roles still instantiated from the templates: %', v_used;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS role_template_versions_no_update ON role_template_versions;
DELETE FROM role_template_versions WHERE published_by = 'migration:000096';
CREATE TRIGGER role_template_versions_no_update
    BEFORE UPDATE OR DELETE ON role_template_versions
    FOR EACH ROW EXECUTE FUNCTION role_template_versions_immutable();

DELETE FROM role_templates WHERE template_code LIKE 'CONTAINMENT\_TENANT\_WIDE\_%\_ROLE';
DELETE FROM permission_definitions WHERE action_name LIKE 'CONTAINMENT\_TENANT\_WIDE\_%';
