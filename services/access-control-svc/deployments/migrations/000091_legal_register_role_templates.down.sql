-- Migration 000091 down: withdraw the templates this migration published.
-- role_template_versions is append-only (trigger from 000009); drop it temporarily, as 000051 down does.
-- Refused while a tenant role was instantiated from one of these templates.
DO $$
DECLARE v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used FROM role_definitions
     WHERE template_code IN ('LEGAL_REGISTER_READER','CORPORATE_SECRETARY','CORPORATE_REGISTER_APPROVER','LEGAL_MATTER_MANAGER','PERMIT_ADMINISTRATOR');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000091 down refused: roles still instantiated from: %', v_used;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS role_template_versions_no_update ON role_template_versions;
DELETE FROM role_template_versions WHERE published_by = 'migration:000091';
DELETE FROM role_templates WHERE template_code IN ('LEGAL_REGISTER_READER','CORPORATE_SECRETARY','CORPORATE_REGISTER_APPROVER','LEGAL_MATTER_MANAGER','PERMIT_ADMINISTRATOR')
   AND NOT EXISTS (SELECT 1 FROM role_template_versions v WHERE v.template_code = role_templates.template_code);
CREATE TRIGGER role_template_versions_no_update
    BEFORE UPDATE OR DELETE ON role_template_versions
    FOR EACH ROW EXECUTE FUNCTION role_template_versions_immutable();
