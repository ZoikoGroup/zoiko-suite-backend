-- Refused while an asset is EXPIRED or CANCELLED: the earlier constraints do not allow those statuses.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ip_assets WHERE status IN ('EXPIRED','CANCELLED')) THEN
        RAISE EXCEPTION '000017 down refused: expired or cancelled assets exist';
    END IF;
END $$;
ALTER TABLE ip_assets DROP CONSTRAINT IF EXISTS ck_ip_office_end;
ALTER TABLE ip_assets DROP CONSTRAINT IF EXISTS ck_ip_status;
ALTER TABLE ip_assets ADD CONSTRAINT ck_ip_status CHECK (status IN ('UNREGISTERED','PENDING','REGISTERED','ABANDONED','ASSIGNED_OUT'));
ALTER TABLE ip_assets DROP COLUMN IF EXISTS office_ended_on, DROP COLUMN IF EXISTS office_end_reason;

CREATE OR REPLACE FUNCTION ip_register_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME = 'ip_assets' THEN
        IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.ip_type IS DISTINCT FROM OLD.ip_type
           OR NEW.created_by IS DISTINCT FROM OLD.created_by OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
            RAISE EXCEPTION 'ip_assets: the owning entity and type of an asset cannot be edited';
        END IF;
        IF OLD.status IN ('ABANDONED','ASSIGNED_OUT') THEN
            RAISE EXCEPTION 'ip_assets: an abandoned or assigned-out asset is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'ip_asset_deadlines' THEN
        IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.due_date IS DISTINCT FROM OLD.due_date
           OR NEW.basis IS DISTINCT FROM OLD.basis OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'ip_asset_deadlines: a deadline''s kind, date and basis cannot be edited';
        END IF;
        IF OLD.status = 'COMPLETED' THEN
            RAISE EXCEPTION 'ip_asset_deadlines: a completed deadline is final';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'ip_licences' THEN
        IF NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.direction IS DISTINCT FROM OLD.direction
           OR NEW.counterparty_name IS DISTINCT FROM OLD.counterparty_name OR NEW.territory IS DISTINCT FROM OLD.territory
           OR NEW.exclusive IS DISTINCT FROM OLD.exclusive OR NEW.starts_on IS DISTINCT FROM OLD.starts_on
           OR NEW.ends_on IS DISTINCT FROM OLD.ends_on OR NEW.contract_id IS DISTINCT FROM OLD.contract_id
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'ip_licences: the terms of a licence cannot be edited, only terminated';
        END IF;
        IF OLD.terminated_on IS NOT NULL THEN
            RAISE EXCEPTION 'ip_licences: a terminated licence is final';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;
