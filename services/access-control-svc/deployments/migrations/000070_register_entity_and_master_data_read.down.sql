-- Migration 000070 down. Refused while any role was made from the templates it
-- published (or VIEWER_AUDITOR_READ_ONLY v6), or any bundle grants one of its
-- two actions. Otherwise withdraws the template versions, the two templates and
-- the two actions.
DO $$
DECLARE
    v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used
      FROM role_definitions
     WHERE template_code IN ('ENTITY_DIRECTORY_READER','MASTER_DATA_READER')
        OR (template_code = 'VIEWER_AUDITOR_READ_ONLY' AND template_version = 6);
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000070 down refused: roles were made from: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a IN ('ENTITY_READ','MASTER_DATA_READ');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000070 down refused: still granted by a bundle: %', v_used;
    END IF;
END
$$;

ALTER TABLE role_template_versions DISABLE TRIGGER role_template_versions_no_update;
DELETE FROM role_template_versions WHERE published_by = 'migration:000070';
ALTER TABLE role_template_versions ENABLE TRIGGER role_template_versions_no_update;
DELETE FROM role_templates WHERE template_code IN ('ENTITY_DIRECTORY_READER','MASTER_DATA_READER');

DO $$
DECLARE
    v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE a IN ('ENTITY_READ','MASTER_DATA_READ');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000070 down refused: still granted by a role template: %', v_used;
    END IF;
    DELETE FROM permission_definitions WHERE action_name IN ('ENTITY_READ','MASTER_DATA_READ');
END
$$;
