-- Migration 000088 down. Refused while a bundle or a role instantiated from the templates still depends on the actions.
DO $$
DECLARE v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a IN ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR','IP_REVIEW_PACK_CONSTRAINT_CERTIFY','IP_REVIEW_PACK_CONSTRAINT_RETIRE')
       AND COALESCE(b.template_code, '') NOT IN ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR_ROLE','IP_REVIEW_PACK_CONSTRAINT_CERTIFIER_ROLE');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000088 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used FROM role_definitions
     WHERE template_code IN ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR_ROLE','IP_REVIEW_PACK_CONSTRAINT_CERTIFIER_ROLE');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000088 down refused: roles still instantiated from the templates: %', v_used;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS role_template_versions_no_update ON role_template_versions;
DELETE FROM role_template_versions WHERE published_by = 'migration:000088';
CREATE TRIGGER role_template_versions_no_update
    BEFORE UPDATE OR DELETE ON role_template_versions
    FOR EACH ROW EXECUTE FUNCTION role_template_versions_immutable();

DELETE FROM role_templates WHERE template_code IN ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR_ROLE','IP_REVIEW_PACK_CONSTRAINT_CERTIFIER_ROLE');
DELETE FROM permission_definitions WHERE action_name IN ('IP_REVIEW_PACK_CONSTRAINT_AUTHOR','IP_REVIEW_PACK_CONSTRAINT_CERTIFY','IP_REVIEW_PACK_CONSTRAINT_RETIRE');
