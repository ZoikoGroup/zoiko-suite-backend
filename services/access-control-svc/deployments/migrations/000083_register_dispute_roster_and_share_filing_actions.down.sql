-- Migration 000083 down. Refused while a bundle or a role instantiated from these versions still depends on the actions.
DO $$
DECLARE v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a IN ('OBLIGATION_DISPUTE_RAISE','OBLIGATION_DISPUTE_REVIEW','OBLIGATION_DISPUTE_ESCALATE','OBLIGATION_DISPUTE_RESOLVE','OBLIGATION_DISPUTE_WITHDRAW','RESOLUTION_ROSTER_SYNC','REGISTER_EVIDENCE_RECORD','SHARE_FILING_RECORD','SHARE_FILING_ACKNOWLEDGE')
       AND COALESCE(b.template_code, '') NOT IN ('RESOLUTION_ADMINISTRATOR','CORPORATE_SECRETARY','OBLIGATION_DISPUTE_RAISER','OBLIGATION_DISPUTE_REVIEWER','SHARE_FILING_CLERK','SHARE_FILING_ACKNOWLEDGER');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000083 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT template_code, ', ') INTO v_used FROM role_definitions
     WHERE template_code IN ('OBLIGATION_DISPUTE_RAISER','OBLIGATION_DISPUTE_REVIEWER','SHARE_FILING_CLERK','SHARE_FILING_ACKNOWLEDGER')
        OR (template_code = 'RESOLUTION_ADMINISTRATOR' AND template_version = 2)
        OR (template_code = 'CORPORATE_SECRETARY' AND template_version = 4);
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000083 down refused: roles still instantiated from these versions: %', v_used;
    END IF;
END
$$;

DROP TRIGGER IF EXISTS role_template_versions_no_update ON role_template_versions;
DELETE FROM role_template_versions WHERE published_by = 'migration:000083';
CREATE TRIGGER role_template_versions_no_update
    BEFORE UPDATE OR DELETE ON role_template_versions
    FOR EACH ROW EXECUTE FUNCTION role_template_versions_immutable();

DELETE FROM role_templates WHERE template_code IN ('OBLIGATION_DISPUTE_RAISER','OBLIGATION_DISPUTE_REVIEWER','SHARE_FILING_CLERK','SHARE_FILING_ACKNOWLEDGER');
DELETE FROM permission_definitions WHERE action_name IN ('OBLIGATION_DISPUTE_RAISE','OBLIGATION_DISPUTE_REVIEW','OBLIGATION_DISPUTE_ESCALATE','OBLIGATION_DISPUTE_RESOLVE','OBLIGATION_DISPUTE_WITHDRAW','RESOLUTION_ROSTER_SYNC','REGISTER_EVIDENCE_RECORD','SHARE_FILING_RECORD','SHARE_FILING_ACKNOWLEDGE');
