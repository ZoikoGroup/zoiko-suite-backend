-- Migration 000035: an accrual (ACC-07) or prepayment (ACC-08) schedule is amended only through an independently approved,
-- versioned amendment (tracker PC-06, SPEC_DEVIATIONS A3).
--
-- ACC-08 §11: "Segregation of duties | Material manual schedule changes require independent approval"; it owns "schedule
-- versions" and answers ExplainScheduleVersion; "Schedule version change cannot rewrite recognized history". ACC-07 §10
-- negative path 2, "Accrual changed after some periods recognized", requires "Block/deny/quarantine or preserve safe state".
-- Before this migration AmendFutureSchedule and ModifyFutureSchedule overwrote total_amount and period_count at once, with
-- no approver and no record of the previous terms.
--
-- * schedule_amendments: one row per requested change. PENDING_APPROVAL until a second person approves or rejects it; the
--   requested terms and the terms they replace are fixed at request; only the decision columns can be written, once.
-- * schedule_version (on both schedule tables): 1 at creation, +1 for each APPROVED amendment. The terms of a schedule can
--   change only together with a version step that an APPROVED amendment for exactly those terms names, so neither the
--   service nor a raw UPDATE can change them unapproved.
-- * schedule_version (on both recognition-instance tables): the schedule version a recognized amount was computed from,
--   so a period recognized under superseded terms is detectable.
--
-- No materiality threshold: R2R §29 leaves "Journal classes requiring maker-checker/dual approval" to Finance Control's
-- risk/materiality matrix, which does not exist, so every amendment needs approval (fail closed). How a schedule that has
-- recognized periods is re-spread is an Accounting decision (tracker PC-06a); until then such an amendment is refused.

ALTER TABLE accrual_schedules    ADD COLUMN schedule_version INT NOT NULL DEFAULT 1 CHECK (schedule_version >= 1);
ALTER TABLE prepayment_schedules ADD COLUMN schedule_version INT NOT NULL DEFAULT 1 CHECK (schedule_version >= 1);
ALTER TABLE accrual_recognition_instances    ADD COLUMN schedule_version INT NOT NULL DEFAULT 1 CHECK (schedule_version >= 1);
ALTER TABLE prepayment_recognition_instances ADD COLUMN schedule_version INT NOT NULL DEFAULT 1 CHECK (schedule_version >= 1);

CREATE TABLE schedule_amendments (
    amendment_id               UUID PRIMARY KEY,
    tenant_id                  VARCHAR(255) NOT NULL,
    legal_entity_id            VARCHAR(255) NOT NULL,
    schedule_kind              VARCHAR(10)  NOT NULL CHECK (schedule_kind IN ('ACCRUAL', 'PREPAYMENT')),
    accrual_schedule_id        UUID REFERENCES accrual_schedules(schedule_id),
    prepayment_schedule_id     UUID REFERENCES prepayment_schedules(schedule_id),
    status                     VARCHAR(20)  NOT NULL CHECK (status IN ('PENDING_APPROVAL', 'APPROVED', 'REJECTED')),
    reason                     TEXT         NOT NULL CHECK (btrim(reason) <> ''),
    from_schedule_version      INT          NOT NULL CHECK (from_schedule_version >= 1),
    previous_total_amount      NUMERIC(18,2) NOT NULL,
    previous_period_count      INT          NOT NULL,
    total_amount               NUMERIC(18,2) NOT NULL CHECK (total_amount > 0),
    period_count               INT          NOT NULL CHECK (period_count >= 1),
    proposed_by_principal_id   VARCHAR(255) NOT NULL,
    proposed_at                TIMESTAMP WITH TIME ZONE NOT NULL,
    decided_by_principal_id    VARCHAR(255),
    decided_at                 TIMESTAMP WITH TIME ZONE,
    decision_reason            TEXT,
    resulting_schedule_version INT,
    CONSTRAINT schedule_amendment_one_schedule CHECK (
        (schedule_kind = 'ACCRUAL'    AND accrual_schedule_id IS NOT NULL AND prepayment_schedule_id IS NULL) OR
        (schedule_kind = 'PREPAYMENT' AND prepayment_schedule_id IS NOT NULL AND accrual_schedule_id IS NULL)),
    -- A CHECK passes when it evaluates to NULL, so every comparison below is NULL-safe (IS [NOT] DISTINCT FROM, COALESCE):
    -- an APPROVED row with no resulting version must fail, not pass as "unknown".
    CONSTRAINT schedule_amendment_decision_shape CHECK (COALESCE(
        (status = 'PENDING_APPROVAL' AND decided_by_principal_id IS NULL AND decided_at IS NULL AND resulting_schedule_version IS NULL) OR
        (status = 'APPROVED' AND decided_by_principal_id IS NOT NULL AND decided_at IS NOT NULL
             AND resulting_schedule_version IS NOT DISTINCT FROM from_schedule_version + 1) OR
        (status = 'REJECTED' AND decided_by_principal_id IS NOT NULL AND decided_at IS NOT NULL AND resulting_schedule_version IS NULL
             AND btrim(COALESCE(decision_reason, '')) <> ''), false)),
    -- The sod_ prefix makes the store report ErrSelfApproval (mapPgError).
    CONSTRAINT sod_schedule_amendment_approver_independent CHECK (
        status <> 'APPROVED' OR decided_by_principal_id IS DISTINCT FROM proposed_by_principal_id)
);

-- At most one amendment awaiting a decision per schedule, and one approved amendment per resulting version.
CREATE UNIQUE INDEX idx_schedule_amendments_one_pending_accrual ON schedule_amendments (accrual_schedule_id)
    WHERE status = 'PENDING_APPROVAL' AND accrual_schedule_id IS NOT NULL;
CREATE UNIQUE INDEX idx_schedule_amendments_one_pending_prepayment ON schedule_amendments (prepayment_schedule_id)
    WHERE status = 'PENDING_APPROVAL' AND prepayment_schedule_id IS NOT NULL;
CREATE UNIQUE INDEX idx_schedule_amendments_version_accrual ON schedule_amendments (accrual_schedule_id, resulting_schedule_version)
    WHERE status = 'APPROVED' AND accrual_schedule_id IS NOT NULL;
CREATE UNIQUE INDEX idx_schedule_amendments_version_prepayment ON schedule_amendments (prepayment_schedule_id, resulting_schedule_version)
    WHERE status = 'APPROVED' AND prepayment_schedule_id IS NOT NULL;
CREATE INDEX idx_schedule_amendments_tenant ON schedule_amendments (tenant_id, schedule_kind);

-- An amendment is decided once; what was requested never changes; nothing is deleted.
CREATE OR REPLACE FUNCTION guard_schedule_amendment_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'schedule_amendments is append-only: DELETE is not permitted';
    END IF;
    IF OLD.status <> 'PENDING_APPROVAL' THEN
        RAISE EXCEPTION 'schedule amendment % is already %', OLD.amendment_id, OLD.status;
    END IF;
    IF (NEW.amendment_id, NEW.tenant_id, NEW.legal_entity_id, NEW.schedule_kind, NEW.accrual_schedule_id, NEW.prepayment_schedule_id,
        NEW.reason, NEW.from_schedule_version, NEW.previous_total_amount, NEW.previous_period_count, NEW.total_amount,
        NEW.period_count, NEW.proposed_by_principal_id, NEW.proposed_at)
       IS DISTINCT FROM
       (OLD.amendment_id, OLD.tenant_id, OLD.legal_entity_id, OLD.schedule_kind, OLD.accrual_schedule_id, OLD.prepayment_schedule_id,
        OLD.reason, OLD.from_schedule_version, OLD.previous_total_amount, OLD.previous_period_count, OLD.total_amount,
        OLD.period_count, OLD.proposed_by_principal_id, OLD.proposed_at) THEN
        RAISE EXCEPTION 'schedule amendment %: only the decision can be recorded', OLD.amendment_id;
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_guard_schedule_amendment_update BEFORE UPDATE ON schedule_amendments
    FOR EACH ROW EXECUTE FUNCTION guard_schedule_amendment_mutation();
CREATE TRIGGER trg_guard_schedule_amendment_delete BEFORE DELETE ON schedule_amendments
    FOR EACH ROW EXECUTE FUNCTION guard_schedule_amendment_mutation();

-- A schedule's terms (total_amount, period_count) and schedule_version change together, by one version, and only to what an
-- APPROVED amendment of that schedule names for that version. The amendment is marked APPROVED first, in the same
-- transaction, so this check sees it.
CREATE OR REPLACE FUNCTION guard_schedule_terms_change() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    approved BOOLEAN;
BEGIN
    IF (NEW.total_amount, NEW.period_count, NEW.schedule_version) IS NOT DISTINCT FROM
       (OLD.total_amount, OLD.period_count, OLD.schedule_version) THEN
        RETURN NEW;
    END IF;
    IF NEW.schedule_version <> OLD.schedule_version + 1 THEN
        RAISE EXCEPTION '% %: the terms change only with an approved amendment (version % to %)',
            TG_TABLE_NAME, OLD.schedule_id, OLD.schedule_version, NEW.schedule_version
            USING ERRCODE = 'P0001';
    END IF;
    IF TG_TABLE_NAME = 'accrual_schedules' THEN
        SELECT EXISTS (SELECT 1 FROM schedule_amendments a
                        WHERE a.tenant_id = NEW.tenant_id AND a.accrual_schedule_id = NEW.schedule_id AND a.status = 'APPROVED'
                          AND a.resulting_schedule_version = NEW.schedule_version
                          AND a.total_amount = NEW.total_amount AND a.period_count = NEW.period_count) INTO approved;
    ELSE
        SELECT EXISTS (SELECT 1 FROM schedule_amendments a
                        WHERE a.tenant_id = NEW.tenant_id AND a.prepayment_schedule_id = NEW.schedule_id AND a.status = 'APPROVED'
                          AND a.resulting_schedule_version = NEW.schedule_version
                          AND a.total_amount = NEW.total_amount AND a.period_count = NEW.period_count) INTO approved;
    END IF;
    IF NOT approved THEN
        RAISE EXCEPTION '% %: no approved amendment names these terms for version %',
            TG_TABLE_NAME, OLD.schedule_id, NEW.schedule_version
            USING ERRCODE = 'P0001';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_accrual_schedules_terms BEFORE UPDATE ON accrual_schedules
    FOR EACH ROW EXECUTE FUNCTION guard_schedule_terms_change();
CREATE TRIGGER trg_prepayment_schedules_terms BEFORE UPDATE ON prepayment_schedules
    FOR EACH ROW EXECUTE FUNCTION guard_schedule_terms_change();

ALTER TABLE schedule_amendments ENABLE ROW LEVEL SECURITY;
ALTER TABLE schedule_amendments FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON schedule_amendments
    FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- Request, approve and reject claim an Idempotency-Key naming the amendment (same house table and rule as 000021 to 000031).
ALTER TABLE command_idempotency
    ADD COLUMN schedule_amendment_id UUID REFERENCES schedule_amendments(amendment_id);
ALTER TABLE command_idempotency
    DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency
    ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
        num_nonnulls(accrual_schedule_id, prepayment_schedule_id,
                     allocation_rule_version_id, fx_revaluation_run_id,
                     migration_batch_id, fiscal_period_id, subledger_control_run_id, trace_verification_id,
                     reopen_request_id, financial_snapshot_id, schedule_amendment_id) = 1
    );
CREATE INDEX idx_command_idempotency_schedule_amendment ON command_idempotency (tenant_id, schedule_amendment_id);
