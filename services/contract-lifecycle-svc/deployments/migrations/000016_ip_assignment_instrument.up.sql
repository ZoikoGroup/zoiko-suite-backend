-- LEG-11: an assignment of IP needs an executed instrument (spec T35, section 13.1).
--
-- The contract that is the executed assignment instrument is recorded on the asset. The deed reference becomes
-- optional (it identifies the deed within the contract), so an assignment is now valid with a contract, as before
-- with a reference. Assets assigned before this migration have a reference and no instrument; that is shown as no
-- instrument recorded, never as one.
ALTER TABLE ip_assets ADD COLUMN IF NOT EXISTS assignment_contract_id TEXT;
ALTER TABLE ip_assets DROP CONSTRAINT IF EXISTS ck_ip_assigned;
ALTER TABLE ip_assets ADD CONSTRAINT ck_ip_assigned CHECK (status <> 'ASSIGNED_OUT' OR (COALESCE(assignee,'') <> '' AND assigned_on IS NOT NULL
    AND (COALESCE(assignment_ref,'') <> '' OR COALESCE(assignment_contract_id,'') <> '')));
