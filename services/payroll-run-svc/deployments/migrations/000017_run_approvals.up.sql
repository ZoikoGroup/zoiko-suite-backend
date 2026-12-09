-- Payroll run approval: independent signers approve the exact calculation snapshot
-- (spec ZS-PP-PAY-021-R P05, F07, AT-12 to AT-14).
--
-- * payroll_runs records who initiated and who calculated the run (processed_by was
--   declared but never set) and the current calculation snapshot: a version bumped on
--   every calculate and the hash of the totals and every slip.
-- * payroll_run_approvals is the append-only signer receipt. Each row is bound to one
--   calculation version and hash, so recalculating voids the old signatures without
--   touching them. The database refuses a receipt from the run's initiator or
--   calculator (maker-checker), a second signature by the same signer on one snapshot,
--   and any UPDATE or DELETE.
-- * Who may sign, for how much and under which delegation is decided by
--   authorization-svc (authority limits, delegations); the receipt keeps its decision id.

ALTER TABLE payroll_runs
    ADD COLUMN IF NOT EXISTS initiated_by        VARCHAR(255),
    ADD COLUMN IF NOT EXISTS calculation_version INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS calculation_hash    VARCHAR(64);

ALTER TABLE payroll_runs
    ADD CONSTRAINT payroll_runs_calculation_hash_check
    CHECK (calculation_hash IS NULL OR calculation_hash ~ '^[0-9a-f]{64}$');

CREATE TABLE IF NOT EXISTS payroll_run_approvals (
    receipt_id           UUID PRIMARY KEY,
    tenant_id            VARCHAR(255) NOT NULL,
    legal_entity_id      VARCHAR(255) NOT NULL,
    run_id               UUID NOT NULL REFERENCES payroll_runs(run_id),
    calculation_version  INTEGER NOT NULL CHECK (calculation_version >= 1),
    calculation_hash     VARCHAR(64) NOT NULL CHECK (calculation_hash ~ '^[0-9a-f]{64}$'),
    decision             VARCHAR(16) NOT NULL CHECK (decision IN ('APPROVE', 'REJECT')),
    approver_id          VARCHAR(255) NOT NULL CHECK (btrim(approver_id) <> ''),
    reason               TEXT NOT NULL CHECK (btrim(reason) <> ''),
    amount_basis         VARCHAR(32) NOT NULL,
    amount               NUMERIC(19, 4) NOT NULL,
    currency             VARCHAR(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    access_decision_id   VARCHAR(255) NOT NULL CHECK (btrim(access_decision_id) <> ''),
    decision_basis       TEXT NOT NULL,
    policy_set_version   VARCHAR(128),
    policy_version       VARCHAR(128),
    idempotency_key      VARCHAR(255) NOT NULL CHECK (btrim(idempotency_key) <> ''),
    request_hash         VARCHAR(64) NOT NULL,
    correlation_id       VARCHAR(255),
    decided_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT payroll_run_approvals_idempotency UNIQUE (tenant_id, run_id, idempotency_key),
    CONSTRAINT payroll_run_approvals_one_per_signer UNIQUE (run_id, calculation_version, approver_id)
);

CREATE INDEX IF NOT EXISTS idx_payroll_run_approvals_run
    ON payroll_run_approvals (tenant_id, run_id, calculation_version);

ALTER TABLE payroll_run_approvals ENABLE ROW LEVEL SECURITY;
ALTER TABLE payroll_run_approvals FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_payroll_run_approvals ON payroll_run_approvals FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

-- A receipt must match the run's CURRENT snapshot when written, and its signer must be
-- neither the initiator nor the calculator. Receipts are never changed or removed.
CREATE OR REPLACE FUNCTION payroll_run_approval_guard() RETURNS trigger AS $$
DECLARE
    r RECORD;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'payroll run approval receipts are append-only'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'payroll_run_approvals_append_only';
    END IF;
    SELECT status, tenant_id, legal_entity_id, initiated_by, processed_by, calculation_version, calculation_hash
      INTO r FROM payroll_runs WHERE run_id = NEW.run_id;
    IF NOT FOUND OR r.tenant_id <> NEW.tenant_id OR r.legal_entity_id <> NEW.legal_entity_id THEN
        RAISE EXCEPTION 'approval receipt for an unknown run'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'payroll_run_approvals_run';
    END IF;
    IF r.status <> 'CALCULATED' THEN
        RAISE EXCEPTION 'only a CALCULATED run can be approved'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'payroll_run_approvals_state';
    END IF;
    IF r.calculation_version <> NEW.calculation_version OR r.calculation_hash IS DISTINCT FROM NEW.calculation_hash THEN
        RAISE EXCEPTION 'approval receipt is for a stale calculation snapshot'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'payroll_run_approvals_snapshot';
    END IF;
    IF NEW.approver_id = r.initiated_by OR NEW.approver_id = r.processed_by THEN
        RAISE EXCEPTION 'the run initiator or calculator cannot sign it'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'payroll_run_approvals_maker_checker';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER payroll_run_approval_guard
    BEFORE INSERT OR UPDATE OR DELETE ON payroll_run_approvals
    FOR EACH ROW EXECUTE FUNCTION payroll_run_approval_guard();
