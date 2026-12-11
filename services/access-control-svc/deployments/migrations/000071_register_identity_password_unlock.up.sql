-- Migration 000071: register IDENTITY_PASSWORD_UNLOCK (11 Dec 2026).
--
-- identity-context-svc POST /v1/principals/{id}/password/unlock lifts the lock
-- that too many wrong passwords put on a password. Since 11 Dec 2026 that lock
-- holds until an administrator lifts it (AUTH_LOCK_UNTIL_UNLOCKED), and the
-- sign-in page tells the person to contact their administrator. The route is
-- guarded like a second-factor reset (the administrator's own recent step-up,
-- a reason, never themselves) and checks this action.
--
--   IDENTITY_PASSWORD_UNLOCK  HIGH: credential recovery, like
--                             IDENTITY_MFA_RESET (ZS-IAM-001 §3), so an
--                             assignment needs independent approval.
--
-- The identity administrator template gains it as version 4 (version 3 plus
-- the unlock). Roles on version 3 move only by an explicit upgrade.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('IDENTITY_PASSWORD_UNLOCK', 'LEGACY', 'HIGH', 'Enforced by identity-context-svc: unlock another principal''s password locked after too many wrong tries (credential recovery)')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('IDENTITY_ADMINISTRATOR', 4,
     ARRAY['IDENTITY_SESSION_READ','IDENTITY_SESSION_INVALIDATE','IDENTITY_PRINCIPAL_READ',
            'IDENTITY_PRINCIPAL_STATUS_SET','IDENTITY_MFA_RESET','IDENTITY_CONTEXT_CACHE_REFRESH',
            'IDENTITY_CONTEXT_TENANT_INVALIDATE','IDENTITY_PRINCIPAL_CREATE',
            'IDENTITY_PASSWORD_RESET_REQUEST','IDENTITY_AUTH_EVENTS_READ','IDENTITY_SUBJECT_MERGE',
            'FEDERATION_READ','FEDERATION_CONFIGURE','FEDERATION_SUSPEND','FEDERATION_LINK',
            'FEDERATION_PROVISIONING_MANAGE','IDENTITY_PASSWORD_UNLOCK'],
     'Adds password unlock: a lock after too many wrong tries now holds until an administrator lifts it', 'migration:000071')
ON CONFLICT (template_code, template_version) DO NOTHING;

-- Same guard as 000026: every template action is a registered, active
-- permission, so a typo fails the migration instead of shipping a role that
-- grants nothing.
DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
