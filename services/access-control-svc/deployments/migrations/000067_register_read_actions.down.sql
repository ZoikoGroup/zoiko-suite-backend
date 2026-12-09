-- Migration 000067 down: withdraw the template versions this migration
-- published, then the two actions. Refused while any bundle or any other
-- template version still names one of them.
--
-- role_template_versions is append-only (trigger from 000009). Drop the trigger
-- temporarily so this migration can withdraw its own published versions.

DROP TRIGGER IF EXISTS role_template_versions_no_update ON role_template_versions;

DELETE FROM role_template_versions
 WHERE published_by = 'migration:000067'
   AND (template_code, template_version) IN (('IAM_ACCESS_ADMINISTRATOR', 3), ('SECURITY_ACCESS_APPROVER', 2));

CREATE TRIGGER role_template_versions_no_update
    BEFORE UPDATE OR DELETE ON role_template_versions
    FOR EACH ROW EXECUTE FUNCTION role_template_versions_immutable();

DO $$
DECLARE
    v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a IN ('iam.role.read', 'iam.access_review.read');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000067 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE a IN ('iam.role.read', 'iam.access_review.read');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000067 down refused: still granted by a role template: %', v_used;
    END IF;
    DELETE FROM permission_definitions WHERE action_name IN ('iam.role.read', 'iam.access_review.read');
END
$$;
