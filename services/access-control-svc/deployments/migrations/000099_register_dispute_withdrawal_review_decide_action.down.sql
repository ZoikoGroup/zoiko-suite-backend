-- Migration 000099 down. Refused while a bundle or a role template version still grants the action.
DO $$
DECLARE v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a = 'OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE';
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000099 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE a = 'OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE';
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000099 down refused: still listed by a role template version: %', v_used;
    END IF;
END
$$;

DELETE FROM permission_definitions WHERE action_name = 'OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE';
