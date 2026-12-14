-- Migration 000072 down. Refused while any bundle or role template names one of the actions.
DO $$
DECLARE
    v_used TEXT;
    v_actions TEXT[] := ARRAY['SHARE_CLASS_CREATE','SHARE_TRANSACTION_PROPOSE','SHARE_TRANSACTION_APPROVE',
        'SHARE_TRANSACTION_EFFECT','SHARE_TRANSACTION_REGISTER','SHARE_REGISTER_READ','OWNERSHIP_SNAPSHOT_CERTIFY'];
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM permission_bundle_defs b, unnest(b.permitted_actions) a WHERE a = ANY (v_actions);
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000072 down refused: still granted by a bundle: %', v_used;
    END IF;
    SELECT string_agg(DISTINCT a, ', ') INTO v_used
      FROM role_template_versions v, unnest(v.permitted_actions) a WHERE a = ANY (v_actions);
    IF v_used IS NOT NULL THEN
        RAISE EXCEPTION '000072 down refused: still granted by a role template: %', v_used;
    END IF;
    DELETE FROM permission_definitions WHERE action_name = ANY (v_actions);
END
$$;
