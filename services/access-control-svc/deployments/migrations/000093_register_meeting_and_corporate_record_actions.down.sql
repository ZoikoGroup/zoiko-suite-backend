-- Migration 000093 down. Refused while a bundle or a role instantiated at version 3 still depends on the actions.
DO $$
DECLARE v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a IN ('MEETING_START','MEETING_ADJOURN','MEETING_RESUME','MEETING_CANCEL','MEETING_COMPLETE',
                 'CORPORATE_RECORD_CREATE','CORPORATE_RECORD_READ','CORPORATE_RECORD_APPROVE',
                 'CORPORATE_RECORD_FILE','CORPORATE_RECORD_EFFECT','CORPORATE_RECORD_WITHDRAW')
       AND COALESCE(b.template_code, '') NOT IN ('LEGAL_REGISTER_READER','CORPORATE_SECRETARY','CORPORATE_REGISTER_APPROVER');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000093 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used FROM role_definitions
     WHERE template_code IN ('LEGAL_REGISTER_READER','CORPORATE_SECRETARY','CORPORATE_REGISTER_APPROVER') AND template_version = 3;
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000093 down refused: roles still on template version 3: %', v_used;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS role_template_versions_no_update ON role_template_versions;
DELETE FROM role_template_versions WHERE published_by = 'migration:000093';
CREATE TRIGGER role_template_versions_no_update
    BEFORE UPDATE OR DELETE ON role_template_versions
    FOR EACH ROW EXECUTE FUNCTION role_template_versions_immutable();

DELETE FROM permission_definitions WHERE action_name IN ('MEETING_START','MEETING_ADJOURN','MEETING_RESUME','MEETING_CANCEL','MEETING_COMPLETE',
    'CORPORATE_RECORD_CREATE','CORPORATE_RECORD_READ','CORPORATE_RECORD_APPROVE',
    'CORPORATE_RECORD_FILE','CORPORATE_RECORD_EFFECT','CORPORATE_RECORD_WITHDRAW');
