-- Migration 000069 down. Refused while any bundle or role template names either action.
DO $$
DECLARE
    v_used TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a
     WHERE a IN ('CONTRACT_VARIATION_PROPOSE', 'CONTRACT_VARIATION_DECIDE');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000069 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE a IN ('CONTRACT_VARIATION_PROPOSE', 'CONTRACT_VARIATION_DECIDE');
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000069 down refused: still granted by a role template: %', v_used;
    END IF;
    DELETE FROM permission_definitions WHERE action_name IN ('CONTRACT_VARIATION_PROPOSE', 'CONTRACT_VARIATION_DECIDE');
END
$$;
