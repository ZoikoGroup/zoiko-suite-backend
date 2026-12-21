-- Migration 000084 down. Refused while a bundle or a role instantiated from these templates still depends on the actions.
DO $$
DECLARE v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a IN ('AUDIT_POPULATION_WRITE','AUDIT_POPULATION_READ','SAMPLE_DESIGN_WRITE','SAMPLE_DESIGN_READ','SAMPLE_EXECUTE')
       AND COALESCE(b.template_code, '') NOT IN ('AUDIT_POPULATION_DESIGNER','AUDIT_SAMPLE_DESIGNER','AUDIT_SAMPLE_EXECUTOR');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000084 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used FROM role_definitions
     WHERE template_code IN ('AUDIT_POPULATION_DESIGNER','AUDIT_SAMPLE_DESIGNER','AUDIT_SAMPLE_EXECUTOR');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000084 down refused: roles still instantiated from these templates: %', v_used;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS role_template_versions_no_update ON role_template_versions;
DELETE FROM role_template_versions WHERE published_by = 'migration:000084';
CREATE TRIGGER role_template_versions_no_update
    BEFORE UPDATE OR DELETE ON role_template_versions
    FOR EACH ROW EXECUTE FUNCTION role_template_versions_immutable();

DELETE FROM role_templates WHERE template_code IN ('AUDIT_POPULATION_DESIGNER','AUDIT_SAMPLE_DESIGNER','AUDIT_SAMPLE_EXECUTOR');
DELETE FROM permission_definitions WHERE action_name IN ('AUDIT_POPULATION_WRITE','AUDIT_POPULATION_READ','SAMPLE_DESIGN_WRITE','SAMPLE_DESIGN_READ','SAMPLE_EXECUTE');
