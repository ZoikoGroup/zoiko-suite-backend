-- Migration 000096 down. Refused while a bundle or a role instantiated from these versions still depends on the actions.
DO $$
DECLARE v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a IN ('ENVELOPE_CREATE','ENVELOPE_AMEND','ENVELOPE_STATUS_UPDATE','ENVELOPE_PROFILE_BIND','PARTICIPANT_MANAGE','PARTICIPANT_READ','PROVIDER_ATTEMPT_RECORD','PROVIDER_ATTEMPT_READ','PROVIDER_ATTEMPT_RECONCILE','COMPLETION_EVIDENCE_SEAL','SIGNATURE_PROFILE_CREATE','SIGNATURE_PROFILE_ACTIVATE','SIGNATURE_PROFILE_RETIRE','SIGNATURE_PROFILE_READ','FILING_REJECT')
       AND COALESCE(b.template_code, '') NOT IN ('SIGNATURE_OPERATOR','SIGNATURE_PROFILE_ADMIN');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000096 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used FROM role_definitions
     WHERE template_code = 'SIGNATURE_PROFILE_ADMIN' OR (template_code = 'SIGNATURE_OPERATOR' AND template_version = 2);
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000096 down refused: roles still instantiated from these versions: %', v_used;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS role_template_versions_no_update ON role_template_versions;
DELETE FROM role_template_versions WHERE published_by = 'migration:000096';
CREATE TRIGGER role_template_versions_no_update
    BEFORE UPDATE OR DELETE ON role_template_versions
    FOR EACH ROW EXECUTE FUNCTION role_template_versions_immutable();

DELETE FROM role_templates WHERE template_code = 'SIGNATURE_PROFILE_ADMIN';
DELETE FROM permission_definitions WHERE action_name IN ('ENVELOPE_CREATE','ENVELOPE_AMEND','ENVELOPE_STATUS_UPDATE','ENVELOPE_PROFILE_BIND','PARTICIPANT_MANAGE','PARTICIPANT_READ','PROVIDER_ATTEMPT_RECORD','PROVIDER_ATTEMPT_READ','PROVIDER_ATTEMPT_RECONCILE','COMPLETION_EVIDENCE_SEAL','SIGNATURE_PROFILE_CREATE','SIGNATURE_PROFILE_ACTIVATE','SIGNATURE_PROFILE_RETIRE','SIGNATURE_PROFILE_READ','FILING_REJECT');
