-- 000020 down: refused while any switch of a class added by 000020 exists in any state. Switch history is append-only
-- (it cannot be deleted), so narrowing the constraint over such rows would either fail or silently drop a containment.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM legal_containment_switches WHERE command_class IN ('PERMIT_CHANGE_APPROVAL','PERMIT_RENEWAL_AUTHORIZATION')) THEN
        RAISE EXCEPTION '000020 down refused: switches of class PERMIT_CHANGE_APPROVAL or PERMIT_RENEWAL_AUTHORIZATION exist; their history cannot be removed';
    END IF;
END
$$;
BEGIN;
ALTER TABLE legal_containment_switches DROP CONSTRAINT IF EXISTS ck_containment_class;
ALTER TABLE legal_containment_switches ADD CONSTRAINT ck_containment_class CHECK (command_class IN ('PERMIT_EVIDENCE_VERIFICATION','PERMIT_CONFLICT_RESOLUTION'));
COMMIT;
