-- Refused while an asset was assigned with an instrument and no deed reference: the earlier constraint needs one.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ip_assets WHERE status = 'ASSIGNED_OUT' AND COALESCE(assignment_ref,'') = '') THEN
        RAISE EXCEPTION '000016 down refused: assets assigned by instrument only exist';
    END IF;
END $$;
ALTER TABLE ip_assets DROP CONSTRAINT IF EXISTS ck_ip_assigned;
ALTER TABLE ip_assets ADD CONSTRAINT ck_ip_assigned CHECK (status <> 'ASSIGNED_OUT' OR (COALESCE(assignee,'') <> '' AND assigned_on IS NOT NULL AND COALESCE(assignment_ref,'') <> ''));
ALTER TABLE ip_assets DROP COLUMN IF EXISTS assignment_contract_id;
