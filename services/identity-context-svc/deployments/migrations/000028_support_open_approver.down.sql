-- Down 000028: refused while a request still waits for an open approver, so
-- rolling back never invents an approver nobody chose.

DO $$
BEGIN
    -- Every tenant's rows, also for a migrating role without BYPASSRLS: the
    -- table forces row security, and the reconciler's read policy is the one
    -- that spans tenants.
    PERFORM set_config('app.support_reconciler', 'true', true);
    IF EXISTS (SELECT 1 FROM support_contexts WHERE approver_principal_id IS NULL) THEN
        RAISE EXCEPTION '000028 down refused: support requests with an open approver exist; approve, end or wait them out first';
    END IF;
END
$$;

COMMENT ON COLUMN support_contexts.approver_principal_id IS NULL;
ALTER TABLE support_contexts ALTER COLUMN approver_principal_id SET NOT NULL;
