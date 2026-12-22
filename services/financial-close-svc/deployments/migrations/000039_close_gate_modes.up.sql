-- Migration 000039: the close gates are set per tenant, legal entity, book and gate: OFF, OBSERVE or ENFORCE (tracker
-- PC-05b; CTO directive ZS-FIN-CTO-002 D4 option B; SPEC_DEVIATIONS B47).
--
-- D4: "tenant/entity/book scoped versioned control mode OFF / OBSERVE / ENFORCE ... enforce before production hard close.
-- Default deny on missing mode/invalid policy or inaccessible gate. Never use deployment-wide toggle to weaken an already
-- enforced entity." Before this migration FINCTRL_CLOSE_GATE_MODE and SUBLEDGER_CONTROL_GATE_MODE decided for every entity
-- of a deployment at once.
--
-- * close_gate_modes: one row per requested mode. A second person approves it (or anyone with approve permission rejects
--   it); each approved row is the next version of its scope. Nothing is updated in place except the decision, once, and
--   nothing is deleted.
-- * Missing means ENFORCE: a scope with no approved row is enforced (the service resolves it), so the first OFF or OBSERVE
--   of a scope is a weakening too.
-- * Weakening (a mode below the previous approved one) needs a change-control reference, checked here so that no raw
--   UPDATE can approve one without it.
-- * book_id '' is the whole legal entity (control runs already use an empty book for everything but ASSETS).

CREATE TABLE close_gate_modes (
    mode_id                   UUID PRIMARY KEY,
    tenant_id                 VARCHAR(255) NOT NULL,
    legal_entity_id           VARCHAR(255) NOT NULL CHECK (btrim(legal_entity_id) <> ''),
    book_id                   VARCHAR(64)  NOT NULL DEFAULT '',
    gate                      VARCHAR(30)  NOT NULL CHECK (gate IN ('FINANCIAL_CONTROL', 'SUBLEDGER_CONTROL')),
    mode                      VARCHAR(10)  NOT NULL CHECK (mode IN ('OFF', 'OBSERVE', 'ENFORCE')),
    version                   INT          NOT NULL CHECK (version >= 1),
    status                    VARCHAR(20)  NOT NULL CHECK (status IN ('PENDING_APPROVAL', 'APPROVED', 'REJECTED')),
    reason                    TEXT         NOT NULL CHECK (btrim(reason) <> ''),
    provisional_until         TIMESTAMP WITH TIME ZONE,
    change_control_ref        TEXT,
    requested_by_principal_id VARCHAR(255) NOT NULL,
    requested_at              TIMESTAMP WITH TIME ZONE NOT NULL,
    decided_by_principal_id   VARCHAR(255),
    decided_at                TIMESTAMP WITH TIME ZONE,
    decision_reason           TEXT,
    -- A CHECK passes when it evaluates to NULL, so the shape is NULL-safe.
    CONSTRAINT close_gate_mode_decision_shape CHECK (COALESCE(
        (status = 'PENDING_APPROVAL' AND decided_by_principal_id IS NULL AND decided_at IS NULL) OR
        (status = 'APPROVED' AND decided_by_principal_id IS NOT NULL AND decided_at IS NOT NULL) OR
        (status = 'REJECTED' AND decided_by_principal_id IS NOT NULL AND decided_at IS NOT NULL
             AND btrim(COALESCE(decision_reason, '')) <> ''), false)),
    -- The sod_ prefix makes the store report ErrSelfApproval (mapPgError).
    CONSTRAINT sod_close_gate_mode_approver_independent CHECK (
        status <> 'APPROVED' OR decided_by_principal_id IS DISTINCT FROM requested_by_principal_id),
    -- Only a weaker mode expires; an enforced scope stays enforced.
    CONSTRAINT close_gate_mode_enforce_not_provisional CHECK (mode <> 'ENFORCE' OR provisional_until IS NULL),
    CONSTRAINT close_gate_mode_provisional_after_request CHECK (provisional_until IS NULL OR provisional_until > requested_at)
);

-- One approved row per version of a scope, one request awaiting a decision per scope.
CREATE UNIQUE INDEX idx_close_gate_modes_version ON close_gate_modes (tenant_id, legal_entity_id, book_id, gate, version)
    WHERE status = 'APPROVED';
CREATE UNIQUE INDEX idx_close_gate_modes_one_pending ON close_gate_modes (tenant_id, legal_entity_id, book_id, gate)
    WHERE status = 'PENDING_APPROVAL';
CREATE INDEX idx_close_gate_modes_entity ON close_gate_modes (tenant_id, legal_entity_id, gate);

-- A request is decided once; what was requested never changes; nothing is deleted.
CREATE OR REPLACE FUNCTION guard_close_gate_mode_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'close_gate_modes is append-only: DELETE is not permitted';
    END IF;
    IF OLD.status <> 'PENDING_APPROVAL' THEN
        RAISE EXCEPTION 'close gate mode % is already %', OLD.mode_id, OLD.status;
    END IF;
    IF (NEW.mode_id, NEW.tenant_id, NEW.legal_entity_id, NEW.book_id, NEW.gate, NEW.mode, NEW.version, NEW.reason,
        NEW.provisional_until, NEW.change_control_ref, NEW.requested_by_principal_id, NEW.requested_at)
       IS DISTINCT FROM
       (OLD.mode_id, OLD.tenant_id, OLD.legal_entity_id, OLD.book_id, OLD.gate, OLD.mode, OLD.version, OLD.reason,
        OLD.provisional_until, OLD.change_control_ref, OLD.requested_by_principal_id, OLD.requested_at) THEN
        RAISE EXCEPTION 'close gate mode %: only the decision can be recorded', OLD.mode_id;
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_guard_close_gate_mode_update BEFORE UPDATE ON close_gate_modes
    FOR EACH ROW EXECUTE FUNCTION guard_close_gate_mode_mutation();
CREATE TRIGGER trg_guard_close_gate_mode_delete BEFORE DELETE ON close_gate_modes
    FOR EACH ROW EXECUTE FUNCTION guard_close_gate_mode_mutation();

-- An approved row is the next version of its scope, and a mode below the previous approved one (no previous row counts as
-- ENFORCE) needs a change-control reference. Runs for an approving UPDATE and for an INSERT that is already APPROVED.
CREATE OR REPLACE FUNCTION guard_close_gate_mode_approval() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    prev_mode    VARCHAR(10);
    prev_version INT;
BEGIN
    IF NEW.status <> 'APPROVED' OR (TG_OP = 'UPDATE' AND OLD.status = 'APPROVED') THEN
        RETURN NEW;
    END IF;
    SELECT m.mode, m.version INTO prev_mode, prev_version
      FROM close_gate_modes m
     WHERE m.tenant_id = NEW.tenant_id AND m.legal_entity_id = NEW.legal_entity_id AND m.book_id = NEW.book_id
       AND m.gate = NEW.gate AND m.status = 'APPROVED' AND m.mode_id <> NEW.mode_id
     ORDER BY m.version DESC LIMIT 1;
    IF NEW.version <> COALESCE(prev_version, 0) + 1 THEN
        RAISE EXCEPTION 'close gate mode %: version % does not follow the approved version %', NEW.mode_id, NEW.version,
            COALESCE(prev_version, 0) USING ERRCODE = 'P0001';
    END IF;
    IF (CASE NEW.mode WHEN 'ENFORCE' THEN 2 WHEN 'OBSERVE' THEN 1 ELSE 0 END)
       < (CASE COALESCE(prev_mode, 'ENFORCE') WHEN 'ENFORCE' THEN 2 WHEN 'OBSERVE' THEN 1 ELSE 0 END)
       AND btrim(COALESCE(NEW.change_control_ref, '')) = '' THEN
        RAISE EXCEPTION 'close gate mode %: weakening % to % needs a change-control reference', NEW.mode_id,
            COALESCE(prev_mode, 'ENFORCE (no mode)'), NEW.mode USING ERRCODE = 'P0001';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_close_gate_mode_approval BEFORE INSERT OR UPDATE ON close_gate_modes
    FOR EACH ROW EXECUTE FUNCTION guard_close_gate_mode_approval();

ALTER TABLE close_gate_modes ENABLE ROW LEVEL SECURITY;
ALTER TABLE close_gate_modes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON close_gate_modes
    FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- Request, approve and reject claim an Idempotency-Key naming the mode row (same house table and rule as 000021 to 000035).
ALTER TABLE command_idempotency
    ADD COLUMN close_gate_mode_id UUID REFERENCES close_gate_modes(mode_id);
ALTER TABLE command_idempotency
    DROP CONSTRAINT chk_command_idempotency_one_target;
ALTER TABLE command_idempotency
    ADD CONSTRAINT chk_command_idempotency_one_target CHECK (
        num_nonnulls(accrual_schedule_id, prepayment_schedule_id,
                     allocation_rule_version_id, fx_revaluation_run_id,
                     migration_batch_id, fiscal_period_id, subledger_control_run_id, trace_verification_id,
                     reopen_request_id, financial_snapshot_id, schedule_amendment_id, close_gate_mode_id) = 1
    );
CREATE INDEX idx_command_idempotency_close_gate_mode ON command_idempotency (tenant_id, close_gate_mode_id);
