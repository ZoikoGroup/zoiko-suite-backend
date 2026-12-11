-- Down 000049. A session made from a grant becomes tenant-wide if this is
-- rolled back while one is ACTIVE, so refuse while any is.
DO $$
BEGIN
    PERFORM set_config('app.platform_scope', 'true', true);
    IF EXISTS (SELECT 1 FROM support_sessions
                WHERE support_context_id IS NOT NULL AND status = 'ACTIVE' AND expires_at > NOW()) THEN
        RAISE EXCEPTION '000049 down refused: live support sessions made from support grants exist; revoke them first';
    END IF;
END
$$;

DROP INDEX IF EXISTS uq_support_sessions_support_context;
ALTER TABLE support_sessions
    DROP COLUMN IF EXISTS subject_principal_id,
    DROP COLUMN IF EXISTS support_context_id;
