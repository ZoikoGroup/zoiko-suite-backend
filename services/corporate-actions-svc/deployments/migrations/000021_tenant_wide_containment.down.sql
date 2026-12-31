-- 000021 down: refused while any tenant-wide switch is PROPOSED or ENGAGED, so a rollback can never silently release a
-- containment. Once every switch is RESTORED or CANCELLED the history is dropped with the tables.
DO $$
BEGIN
    IF to_regclass('legal_tenant_containment') IS NOT NULL
       AND EXISTS (SELECT 1 FROM legal_tenant_containment WHERE status IN ('PROPOSED','ENGAGED')) THEN
        RAISE EXCEPTION '000021 down refused: tenant-wide containment switches are still open; restore or cancel them first';
    END IF;
END
$$;
BEGIN;
DROP TABLE IF EXISTS legal_tenant_containment_audit;
DROP TABLE IF EXISTS legal_tenant_containment;
DROP FUNCTION IF EXISTS legal_tenant_containment_audit_guard();
DROP FUNCTION IF EXISTS legal_tenant_containment_guard();
COMMIT;
