-- Reverts 000033. Loses only Q5 data: pack constraints, review-required schedules (they have no date), the floor/anchor
-- provenance columns, and the successor/exception record of a retirement.
BEGIN;
DROP POLICY IF EXISTS ip_review_policies_sweep_scan ON ip_review_policies;
DROP TABLE IF EXISTS ip_review_pack_constraints;
DROP FUNCTION IF EXISTS ip_review_pack_constraint_guard();

DELETE FROM ip_review_schedules WHERE next_review_on IS NULL OR anchor_on IS NULL;
ALTER TABLE ip_review_schedules DROP CONSTRAINT IF EXISTS ck_irs_date_or_required;
ALTER TABLE ip_review_schedules DROP CONSTRAINT IF EXISTS ck_irs_pack_requirement;
ALTER TABLE ip_review_schedules DROP CONSTRAINT IF EXISTS ck_irs_anchor;
UPDATE ip_review_schedules SET anchor_kind = 'ASSET_CREATED' WHERE anchor_kind IN ('LEGAL_FILED_ON','LEGAL_REGISTERED_ON','UNKNOWN');
ALTER TABLE ip_review_schedules ADD CONSTRAINT ck_irs_anchor CHECK (anchor_kind IN ('LAST_REVIEW','POLICY_EFFECTIVE','ASSET_CREATED'));
DROP INDEX IF EXISTS idx_irs_review_required;
ALTER TABLE ip_review_schedules DROP COLUMN IF EXISTS review_required, DROP COLUMN IF EXISTS review_required_reason,
    DROP COLUMN IF EXISTS floor_binding, DROP COLUMN IF EXISTS floor_constraint_id, DROP COLUMN IF EXISTS floor_pack_id,
    DROP COLUMN IF EXISTS floor_pack_version, DROP COLUMN IF EXISTS pack_requirement, DROP COLUMN IF EXISTS evaluated_at;
ALTER TABLE ip_review_schedules ALTER COLUMN anchor_on SET NOT NULL;
ALTER TABLE ip_review_schedules ALTER COLUMN next_review_on SET NOT NULL;

CREATE OR REPLACE FUNCTION ip_review_schedule_bump() RETURNS trigger AS $$
BEGIN
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id OR NEW.asset_id IS DISTINCT FROM OLD.asset_id THEN
        RAISE EXCEPTION 'ip_review_schedules: tenant and asset cannot change';
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- The change log is append-only: its rows stay. The Q5 kinds and outcomes are folded into the original vocabulary
-- by dropping the rows that cannot be expressed there is not possible, so the down migration refuses if any exist.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM ip_review_schedule_changes WHERE change_kind IN ('AUTO_CREATE','AUTO_RECOMPUTE','RETIREMENT_RECOMPUTE')
               OR outcome = 'REVIEW_REQUIRED' OR applied_next_review IS NULL) THEN
        RAISE EXCEPTION 'cannot revert 000033: the append-only change log holds Q5 records';
    END IF;
END $$;
ALTER TABLE ip_review_schedule_changes DROP COLUMN IF EXISTS anchor_kind, DROP COLUMN IF EXISTS anchor_on,
    DROP COLUMN IF EXISTS floor_binding, DROP COLUMN IF EXISTS floor_constraint_id;
ALTER TABLE ip_review_schedule_changes DROP CONSTRAINT IF EXISTS ck_irsc_kind;
ALTER TABLE ip_review_schedule_changes ADD CONSTRAINT ck_irsc_kind CHECK (change_kind IN ('INITIAL','BACKFILL','REVIEW_COMPLETED'));
ALTER TABLE ip_review_schedule_changes DROP CONSTRAINT IF EXISTS ck_irsc_outcome;
ALTER TABLE ip_review_schedule_changes ADD CONSTRAINT ck_irsc_outcome CHECK (outcome IN ('SET','MOVED_EARLIER','MOVED_LATER','UNCHANGED','PRESERVED_OVERDUE','REVIEW_COMPLETED'));
ALTER TABLE ip_review_schedule_changes ALTER COLUMN computed_next_review SET NOT NULL;
ALTER TABLE ip_review_schedule_changes ALTER COLUMN applied_next_review SET NOT NULL;

DROP INDEX IF EXISTS uq_ip_review_policies_scope_effective;
CREATE UNIQUE INDEX IF NOT EXISTS uq_ip_review_policies_scope_effective
    ON ip_review_policies (tenant_id, COALESCE(legal_entity_id,''), COALESCE(ip_type,''), COALESCE(risk_tier,''), effective_from)
    WHERE status = 'APPROVED';
CREATE OR REPLACE FUNCTION ip_review_policy_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ip_review_policies rows are never deleted';
    END IF;
    IF NEW.policy_id IS DISTINCT FROM OLD.policy_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.policy_key IS DISTINCT FROM OLD.policy_key OR NEW.policy_version IS DISTINCT FROM OLD.policy_version
       OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.ip_type IS DISTINCT FROM OLD.ip_type
       OR NEW.risk_tier IS DISTINCT FROM OLD.risk_tier OR NEW.cadence_unit IS DISTINCT FROM OLD.cadence_unit
       OR NEW.cadence_value IS DISTINCT FROM OLD.cadence_value OR NEW.effective_from IS DISTINCT FROM OLD.effective_from
       OR NEW.reason IS DISTINCT FROM OLD.reason OR NEW.authored_by IS DISTINCT FROM OLD.authored_by
       OR NEW.authored_at IS DISTINCT FROM OLD.authored_at THEN
        RAISE EXCEPTION 'ip_review_policies: policy content is immutable; publish a new policy_version';
    END IF;
    IF NOT ((OLD.status = 'DRAFT' AND NEW.status IN ('APPROVED','RETIRED')) OR (OLD.status = 'APPROVED' AND NEW.status = 'RETIRED')) THEN
        RAISE EXCEPTION 'ip_review_policies: illegal status change % -> %', OLD.status, NEW.status;
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
ALTER TABLE ip_review_policies DROP CONSTRAINT IF EXISTS ck_irp_legal_anchor;
ALTER TABLE ip_review_policies DROP CONSTRAINT IF EXISTS ck_irp_jurisdiction;
ALTER TABLE ip_review_policies DROP COLUMN IF EXISTS jurisdiction, DROP COLUMN IF EXISTS legal_anchor,
    DROP COLUMN IF EXISTS successor_policy_id, DROP COLUMN IF EXISTS retirement_exception_ref, DROP COLUMN IF EXISTS retirement_impact_digest;
COMMIT;
