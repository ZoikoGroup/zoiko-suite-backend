-- CTO round 2 directive, Q5 (IP review cadence): pack floor, first-review anchor, safe retirement, automatic schedules.
--
--   (a) FLOOR      ip_review_pack_constraints: what a certified mandatory pack says about review of an asset in a
--                  jurisdiction (a maximum interval, a required anchor date) or that it requires nothing. Every row
--                  names the pack id and version it comes from. A tenant policy may be stricter, never looser. This
--                  migration seeds NO row: the legal content comes from the pack owners.
--   (b) ANCHOR     policies state which legal date (FILED_ON / REGISTERED_ON / none) a cadence counts from. The
--                  schedule no longer restarts at the policy's effective date: approving a policy is not a reset.
--                  An asset with no usable anchor gets review_required (no date) instead of an invented one.
--   (c) RETIREMENT retiring an APPROVED policy needs a successor or a recorded governed exception.
--   (d) AUTOMATIC  schedules are created and recomputed by the sweep and at asset creation; evaluated_at lets the sweep
--                  find work without rescanning everything, and does not count as a schedule change.
-- Content of a policy stays immutable; the new content columns are covered by the guard.
BEGIN;

-- ---- policies: jurisdiction scope, legal anchor, retirement record ----
ALTER TABLE ip_review_policies ADD COLUMN IF NOT EXISTS jurisdiction TEXT;
ALTER TABLE ip_review_policies ADD COLUMN IF NOT EXISTS legal_anchor TEXT NOT NULL DEFAULT 'NONE';
ALTER TABLE ip_review_policies ADD COLUMN IF NOT EXISTS successor_policy_id TEXT;
ALTER TABLE ip_review_policies ADD COLUMN IF NOT EXISTS retirement_exception_ref TEXT;
ALTER TABLE ip_review_policies ADD COLUMN IF NOT EXISTS retirement_impact_digest TEXT;
ALTER TABLE ip_review_policies DROP CONSTRAINT IF EXISTS ck_irp_legal_anchor;
ALTER TABLE ip_review_policies ADD CONSTRAINT ck_irp_legal_anchor CHECK (legal_anchor IN ('NONE','FILED_ON','REGISTERED_ON'));
ALTER TABLE ip_review_policies DROP CONSTRAINT IF EXISTS ck_irp_jurisdiction;
ALTER TABLE ip_review_policies ADD CONSTRAINT ck_irp_jurisdiction CHECK (jurisdiction IS NULL OR btrim(jurisdiction) <> '');

DROP INDEX IF EXISTS uq_ip_review_policies_scope_effective;
CREATE UNIQUE INDEX IF NOT EXISTS uq_ip_review_policies_scope_effective
    ON ip_review_policies (tenant_id, COALESCE(legal_entity_id,''), COALESCE(ip_type,''), COALESCE(risk_tier,''), COALESCE(jurisdiction,''), effective_from)
    WHERE status = 'APPROVED';

CREATE OR REPLACE FUNCTION ip_review_policy_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ip_review_policies rows are never deleted';
    END IF;
    IF NEW.policy_id IS DISTINCT FROM OLD.policy_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.policy_key IS DISTINCT FROM OLD.policy_key OR NEW.policy_version IS DISTINCT FROM OLD.policy_version
       OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.ip_type IS DISTINCT FROM OLD.ip_type
       OR NEW.risk_tier IS DISTINCT FROM OLD.risk_tier OR NEW.jurisdiction IS DISTINCT FROM OLD.jurisdiction
       OR NEW.legal_anchor IS DISTINCT FROM OLD.legal_anchor OR NEW.cadence_unit IS DISTINCT FROM OLD.cadence_unit
       OR NEW.cadence_value IS DISTINCT FROM OLD.cadence_value OR NEW.effective_from IS DISTINCT FROM OLD.effective_from
       OR NEW.reason IS DISTINCT FROM OLD.reason OR NEW.authored_by IS DISTINCT FROM OLD.authored_by
       OR NEW.authored_at IS DISTINCT FROM OLD.authored_at THEN
        RAISE EXCEPTION 'ip_review_policies: policy content is immutable; publish a new policy_version';
    END IF;
    IF NOT ((OLD.status = 'DRAFT' AND NEW.status IN ('APPROVED','RETIRED')) OR (OLD.status = 'APPROVED' AND NEW.status = 'RETIRED')) THEN
        RAISE EXCEPTION 'ip_review_policies: illegal status change % -> %', OLD.status, NEW.status;
    END IF;
    -- Q5(c): an APPROVED policy governs assets; it is retired only with a successor or a recorded exception, and by
    -- someone other than its author and approver (independent approval).
    IF OLD.status = 'APPROVED' AND NEW.status = 'RETIRED' THEN
        IF COALESCE(btrim(NEW.successor_policy_id),'') = '' AND COALESCE(btrim(NEW.retirement_exception_ref),'') = '' THEN
            RAISE EXCEPTION 'ip_review_policies: retiring an approved policy needs a successor or a governed exception';
        END IF;
        IF lower(btrim(NEW.retired_by)) = lower(btrim(OLD.authored_by)) OR lower(btrim(NEW.retired_by)) = lower(btrim(COALESCE(OLD.approved_by,''))) THEN
            RAISE EXCEPTION 'ip_review_policies: retirement must be approved by someone other than the author and the approver';
        END IF;
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- ---- pack constraints (the floor) ----
CREATE TABLE IF NOT EXISTS ip_review_pack_constraints (
    constraint_id      TEXT        NOT NULL,
    tenant_id          TEXT        NOT NULL,
    constraint_key     TEXT        NOT NULL,
    constraint_version INT         NOT NULL,
    -- '*' says the requirement is the same in every jurisdiction.
    jurisdiction       TEXT        NOT NULL,
    ip_type            TEXT,
    requirement        TEXT        NOT NULL,
    max_unit           TEXT,
    max_value          INT,
    required_anchor    TEXT,
    pack_id            TEXT        NOT NULL,
    pack_version       TEXT        NOT NULL,
    legal_source_ref   TEXT        NOT NULL,
    effective_from     DATE        NOT NULL,
    status             TEXT        NOT NULL DEFAULT 'DRAFT',
    authored_by        TEXT        NOT NULL,
    authored_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    certified_by       TEXT,
    certified_at       TIMESTAMPTZ,
    certification_note TEXT,
    retired_by         TEXT,
    retired_at         TIMESTAMPTZ,
    retirement_reason  TEXT,
    row_version        BIGINT      NOT NULL DEFAULT 1,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (constraint_id, tenant_id),
    CONSTRAINT uq_irpc_version UNIQUE (tenant_id, constraint_key, constraint_version),
    CONSTRAINT ck_irpc_requirement CHECK (requirement IN ('MAX_INTERVAL','NONE_REQUIRED')),
    CONSTRAINT ck_irpc_interval CHECK (
        (requirement = 'MAX_INTERVAL' AND max_unit IN ('MONTHS','DAYS')
            AND ((max_unit = 'MONTHS' AND max_value BETWEEN 1 AND 120) OR (max_unit = 'DAYS' AND max_value BETWEEN 1 AND 3660)))
     OR (requirement = 'NONE_REQUIRED' AND max_unit IS NULL AND max_value IS NULL AND required_anchor IS NULL)),
    CONSTRAINT ck_irpc_anchor CHECK (required_anchor IS NULL OR required_anchor IN ('FILED_ON','REGISTERED_ON')),
    CONSTRAINT ck_irpc_ip_type CHECK (ip_type IS NULL OR ip_type IN ('PATENT','TRADEMARK','COPYRIGHT','DESIGN','DOMAIN','TRADE_SECRET','OTHER')),
    CONSTRAINT ck_irpc_pack CHECK (btrim(pack_id) <> '' AND btrim(pack_version) <> '' AND btrim(legal_source_ref) <> '' AND btrim(jurisdiction) <> ''),
    CONSTRAINT ck_irpc_status CHECK (status IN ('DRAFT','CERTIFIED','RETIRED')),
    CONSTRAINT ck_irpc_maker_checker CHECK (certified_by IS NULL OR lower(btrim(certified_by)) <> lower(btrim(authored_by))),
    CONSTRAINT ck_irpc_certified CHECK (status <> 'CERTIFIED' OR (certified_by IS NOT NULL AND certified_at IS NOT NULL)),
    CONSTRAINT ck_irpc_retired CHECK (status <> 'RETIRED' OR (retired_by IS NOT NULL AND retired_at IS NOT NULL AND COALESCE(btrim(retirement_reason),'') <> ''))
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_irpc_scope_effective
    ON ip_review_pack_constraints (tenant_id, jurisdiction, COALESCE(ip_type,''), effective_from) WHERE status = 'CERTIFIED';
CREATE INDEX IF NOT EXISTS idx_irpc_tenant ON ip_review_pack_constraints (tenant_id, status);

CREATE OR REPLACE FUNCTION ip_review_pack_constraint_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ip_review_pack_constraints rows are never deleted';
    END IF;
    IF NEW.constraint_id IS DISTINCT FROM OLD.constraint_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.constraint_key IS DISTINCT FROM OLD.constraint_key OR NEW.constraint_version IS DISTINCT FROM OLD.constraint_version
       OR NEW.jurisdiction IS DISTINCT FROM OLD.jurisdiction OR NEW.ip_type IS DISTINCT FROM OLD.ip_type
       OR NEW.requirement IS DISTINCT FROM OLD.requirement OR NEW.max_unit IS DISTINCT FROM OLD.max_unit
       OR NEW.max_value IS DISTINCT FROM OLD.max_value OR NEW.required_anchor IS DISTINCT FROM OLD.required_anchor
       OR NEW.pack_id IS DISTINCT FROM OLD.pack_id OR NEW.pack_version IS DISTINCT FROM OLD.pack_version
       OR NEW.legal_source_ref IS DISTINCT FROM OLD.legal_source_ref OR NEW.effective_from IS DISTINCT FROM OLD.effective_from
       OR NEW.authored_by IS DISTINCT FROM OLD.authored_by OR NEW.authored_at IS DISTINCT FROM OLD.authored_at THEN
        RAISE EXCEPTION 'ip_review_pack_constraints: content is immutable; publish a new constraint_version';
    END IF;
    IF NOT ((OLD.status = 'DRAFT' AND NEW.status IN ('CERTIFIED','RETIRED')) OR (OLD.status = 'CERTIFIED' AND NEW.status = 'RETIRED')) THEN
        RAISE EXCEPTION 'ip_review_pack_constraints: illegal status change % -> %', OLD.status, NEW.status;
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_ip_review_pack_constraints_guard ON ip_review_pack_constraints;
CREATE TRIGGER trg_ip_review_pack_constraints_guard BEFORE UPDATE OR DELETE ON ip_review_pack_constraints
    FOR EACH ROW EXECUTE FUNCTION ip_review_pack_constraint_guard();

ALTER TABLE ip_review_pack_constraints ENABLE ROW LEVEL SECURITY;
ALTER TABLE ip_review_pack_constraints FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ip_review_pack_constraints_tenant_isolation ON ip_review_pack_constraints;
CREATE POLICY ip_review_pack_constraints_tenant_isolation ON ip_review_pack_constraints FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- ---- schedules: no date when there is no verified anchor; floor and evaluation provenance ----
ALTER TABLE ip_review_schedules ALTER COLUMN anchor_on DROP NOT NULL;
ALTER TABLE ip_review_schedules ALTER COLUMN next_review_on DROP NOT NULL;
ALTER TABLE ip_review_schedules ADD COLUMN IF NOT EXISTS review_required BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE ip_review_schedules ADD COLUMN IF NOT EXISTS review_required_reason TEXT;
ALTER TABLE ip_review_schedules ADD COLUMN IF NOT EXISTS floor_binding BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE ip_review_schedules ADD COLUMN IF NOT EXISTS floor_constraint_id TEXT;
ALTER TABLE ip_review_schedules ADD COLUMN IF NOT EXISTS floor_pack_id TEXT;
ALTER TABLE ip_review_schedules ADD COLUMN IF NOT EXISTS floor_pack_version TEXT;
ALTER TABLE ip_review_schedules ADD COLUMN IF NOT EXISTS pack_requirement TEXT NOT NULL DEFAULT 'UNKNOWN';
ALTER TABLE ip_review_schedules ADD COLUMN IF NOT EXISTS evaluated_at TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE ip_review_schedules DROP CONSTRAINT IF EXISTS ck_irs_anchor;
ALTER TABLE ip_review_schedules ADD CONSTRAINT ck_irs_anchor CHECK (anchor_kind IN
    ('LAST_REVIEW','POLICY_EFFECTIVE','ASSET_CREATED','LEGAL_FILED_ON','LEGAL_REGISTERED_ON','UNKNOWN'));
ALTER TABLE ip_review_schedules DROP CONSTRAINT IF EXISTS ck_irs_pack_requirement;
ALTER TABLE ip_review_schedules ADD CONSTRAINT ck_irs_pack_requirement CHECK (pack_requirement IN ('CERTIFIED_CONSTRAINT','NONE_DECLARED','UNKNOWN'));
ALTER TABLE ip_review_schedules DROP CONSTRAINT IF EXISTS ck_irs_date_or_required;
ALTER TABLE ip_review_schedules ADD CONSTRAINT ck_irs_date_or_required CHECK (
    (review_required AND next_review_on IS NULL AND COALESCE(btrim(review_required_reason),'') <> '')
 OR (NOT review_required AND next_review_on IS NOT NULL AND anchor_on IS NOT NULL));
CREATE INDEX IF NOT EXISTS idx_irs_review_required ON ip_review_schedules (tenant_id) WHERE review_required;

-- A schedule changes row_version only when the schedule changes; re-evaluating it with the same result is not a change.
CREATE OR REPLACE FUNCTION ip_review_schedule_bump() RETURNS trigger AS $$
BEGIN
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id OR NEW.asset_id IS DISTINCT FROM OLD.asset_id THEN
        RAISE EXCEPTION 'ip_review_schedules: tenant and asset cannot change';
    END IF;
    IF (to_jsonb(NEW) - 'evaluated_at' - 'updated_at' - 'row_version') = (to_jsonb(OLD) - 'evaluated_at' - 'updated_at' - 'row_version') THEN
        NEW.row_version := OLD.row_version;
        NEW.updated_at := OLD.updated_at;
        RETURN NEW;
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- ---- change log: kinds and outcomes for the automatic path, and the floor/anchor that produced each date ----
ALTER TABLE ip_review_schedule_changes ALTER COLUMN computed_next_review DROP NOT NULL;
ALTER TABLE ip_review_schedule_changes ALTER COLUMN applied_next_review DROP NOT NULL;
ALTER TABLE ip_review_schedule_changes ADD COLUMN IF NOT EXISTS anchor_kind TEXT;
ALTER TABLE ip_review_schedule_changes ADD COLUMN IF NOT EXISTS anchor_on DATE;
ALTER TABLE ip_review_schedule_changes ADD COLUMN IF NOT EXISTS floor_binding BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE ip_review_schedule_changes ADD COLUMN IF NOT EXISTS floor_constraint_id TEXT;
ALTER TABLE ip_review_schedule_changes DROP CONSTRAINT IF EXISTS ck_irsc_kind;
ALTER TABLE ip_review_schedule_changes ADD CONSTRAINT ck_irsc_kind CHECK (change_kind IN
    ('INITIAL','BACKFILL','REVIEW_COMPLETED','AUTO_CREATE','AUTO_RECOMPUTE','RETIREMENT_RECOMPUTE'));
ALTER TABLE ip_review_schedule_changes DROP CONSTRAINT IF EXISTS ck_irsc_outcome;
ALTER TABLE ip_review_schedule_changes ADD CONSTRAINT ck_irsc_outcome CHECK (outcome IN
    ('SET','MOVED_EARLIER','MOVED_LATER','UNCHANGED','PRESERVED_OVERDUE','REVIEW_COMPLETED','REVIEW_REQUIRED'));

-- The schedule sweep finds work across tenants (SELECT only, the same switch as the other IP sweeps); every write is then
-- made in a transaction scoped to the asset's tenant.
DROP POLICY IF EXISTS ip_review_policies_sweep_scan ON ip_review_policies;
CREATE POLICY ip_review_policies_sweep_scan ON ip_review_policies FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.ip_sweep', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS ip_review_pack_constraints_sweep_scan ON ip_review_pack_constraints;
CREATE POLICY ip_review_pack_constraints_sweep_scan ON ip_review_pack_constraints FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.ip_sweep', true), ''), 'false') = 'true');

COMMIT;
