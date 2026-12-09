-- Migration 000069 down: withdraw VIEWER_AUDITOR_READ_ONLY v5. Refused while
-- any role was made from version 5.
DO $$
DECLARE
    v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT role_code, ', ') INTO v_used
      FROM role_definitions
     WHERE template_code = 'VIEWER_AUDITOR_READ_ONLY' AND template_version = 5;
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000069 down refused: roles were made from VIEWER_AUDITOR_READ_ONLY v5: %', v_used;
    END IF;
END
$$;

ALTER TABLE role_template_versions DISABLE TRIGGER role_template_versions_no_update;
DELETE FROM role_template_versions
 WHERE published_by = 'migration:000069'
   AND template_code = 'VIEWER_AUDITOR_READ_ONLY' AND template_version = 5;
ALTER TABLE role_template_versions ENABLE TRIGGER role_template_versions_no_update;
