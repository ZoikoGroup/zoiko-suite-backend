-- 000011 down: refused while any switch is ENGAGED or PROPOSED, so a rollback can never silently release a containment.
DO $$
BEGIN
    IF to_regclass('legal_containment_switches') IS NOT NULL
       AND EXISTS (SELECT 1 FROM legal_containment_switches WHERE status IN ('PROPOSED','ENGAGED')) THEN
        RAISE EXCEPTION '000011 down refused: containment switches are still open; restore or cancel them first';
    END IF;
END
$$;
BEGIN;
DROP TABLE IF EXISTS legal_containment_audit;
DROP TABLE IF EXISTS legal_containment_switches;
DROP FUNCTION IF EXISTS legal_containment_audit_guard();
DROP FUNCTION IF EXISTS legal_containment_switch_guard();
COMMIT;
