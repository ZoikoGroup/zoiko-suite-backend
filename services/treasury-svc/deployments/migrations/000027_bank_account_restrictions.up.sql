-- TR-09 (treasury A14), CTO directive ZS-FIN-CTO-002 T12: restricted cash comes
-- from governed records on the bank account (BNK-01), not from a figure the
-- caller types into a cash-position request.
--
-- One append-only register of requests, each decided by a second person:
--   RESTRICT  an amount of the account's cash is restricted (pledge, escrow,
--             legal hold, ...) from effective_from to effective_to. With
--             target_request_id it supersedes (amends) an earlier RESTRICT.
--   RELEASE   ends the RESTRICT or ATTEST named by target_request_id from
--             effective_from (revocation).
--   ATTEST    certifies that the account's restrictions are completely
--             recorded as of effective_from, whether there are any or not.
--             Without an approved, unreleased ATTEST the account's
--             restrictions are UNKNOWN, never zero.
-- A request is PENDING_APPROVAL until an approver other than the proposer
-- approves or rejects it; only the decision columns of a pending request can
-- change afterwards, and no row is ever deleted.
CREATE TABLE bank_account_restriction_requests (
    request_id               UUID PRIMARY KEY,
    tenant_id                VARCHAR(255) NOT NULL,
    legal_entity_id          VARCHAR(255) NOT NULL,
    bank_account_id          UUID NOT NULL REFERENCES bank_accounts(bank_account_id),
    action                   TEXT NOT NULL CHECK (action IN ('RESTRICT', 'RELEASE', 'ATTEST')),
    target_request_id        UUID REFERENCES bank_account_restriction_requests(request_id),
    restriction_type         TEXT,
    currency_code            TEXT,
    amount                   NUMERIC,
    excluded_by_bank         BOOLEAN,
    effective_from           DATE NOT NULL,
    effective_to             DATE,
    evidence_ref             TEXT NOT NULL CHECK (btrim(evidence_ref) <> ''),
    reason                   TEXT NOT NULL CHECK (btrim(reason) <> ''),
    status                   TEXT NOT NULL DEFAULT 'PENDING_APPROVAL'
                                 CHECK (status IN ('PENDING_APPROVAL', 'APPROVED', 'REJECTED')),
    proposed_by_principal_id TEXT NOT NULL CHECK (btrim(proposed_by_principal_id) <> ''),
    proposed_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by_principal_id  TEXT,
    decided_at               TIMESTAMPTZ,
    decision_reason          TEXT,
    request_key              TEXT NOT NULL CHECK (btrim(request_key) <> ''),
    request_hash             TEXT NOT NULL,
    CONSTRAINT bank_account_restriction_request_key UNIQUE (tenant_id, request_key),
    -- What each action carries. CHECKs pass on NULL, hence COALESCE(..., false).
    CONSTRAINT bank_account_restriction_request_shape CHECK (COALESCE(
        (action = 'RESTRICT'
            AND btrim(COALESCE(restriction_type, '')) <> '' AND btrim(COALESCE(currency_code, '')) <> ''
            AND amount > 0 AND excluded_by_bank IS NOT NULL
            AND (effective_to IS NULL OR effective_to >= effective_from))
        OR (action = 'RELEASE' AND target_request_id IS NOT NULL
            AND restriction_type IS NULL AND currency_code IS NULL AND amount IS NULL
            AND excluded_by_bank IS NULL AND effective_to IS NULL)
        OR (action = 'ATTEST' AND target_request_id IS NULL
            AND restriction_type IS NULL AND currency_code IS NULL AND amount IS NULL
            AND excluded_by_bank IS NULL AND effective_to IS NULL), false)),
    CONSTRAINT bank_account_restriction_decision_shape CHECK (COALESCE(
        (status = 'PENDING_APPROVAL' AND decided_by_principal_id IS NULL AND decided_at IS NULL)
        OR (status = 'APPROVED' AND btrim(COALESCE(decided_by_principal_id, '')) <> '' AND decided_at IS NOT NULL)
        OR (status = 'REJECTED' AND btrim(COALESCE(decided_by_principal_id, '')) <> '' AND decided_at IS NOT NULL
            AND btrim(COALESCE(decision_reason, '')) <> ''), false)),
    -- The sod_ prefix is the service's self-approval mapping.
    CONSTRAINT sod_bank_account_restriction_approver_independent
        CHECK (status <> 'APPROVED' OR decided_by_principal_id IS DISTINCT FROM proposed_by_principal_id)
);

CREATE INDEX idx_bank_account_restriction_requests_account
    ON bank_account_restriction_requests (tenant_id, bank_account_id, status);
-- One pending, and one approved, release or supersession per target.
CREATE UNIQUE INDEX idx_bank_account_restriction_one_pending_change
    ON bank_account_restriction_requests (target_request_id) WHERE status = 'PENDING_APPROVAL';
CREATE UNIQUE INDEX idx_bank_account_restriction_one_approved_change
    ON bank_account_restriction_requests (target_request_id) WHERE status = 'APPROVED';
-- The same restriction cannot be recorded twice (double deduction).
CREATE UNIQUE INDEX idx_bank_account_restriction_no_duplicate
    ON bank_account_restriction_requests (tenant_id, bank_account_id, evidence_ref, effective_from, amount)
    WHERE action = 'RESTRICT' AND status <> 'REJECTED' AND target_request_id IS NULL;

CREATE OR REPLACE FUNCTION guard_bank_account_restriction_request() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'bank_account_restriction_requests rows are never deleted';
    END IF;
    IF OLD.status <> 'PENDING_APPROVAL' THEN
        RAISE EXCEPTION 'restriction request % is % and can no longer change', OLD.request_id, OLD.status;
    END IF;
    IF (NEW.request_id, NEW.tenant_id, NEW.legal_entity_id, NEW.bank_account_id, NEW.action, NEW.target_request_id,
        NEW.restriction_type, NEW.currency_code, NEW.amount, NEW.excluded_by_bank, NEW.effective_from, NEW.effective_to,
        NEW.evidence_ref, NEW.reason, NEW.proposed_by_principal_id, NEW.proposed_at, NEW.request_key, NEW.request_hash)
       IS DISTINCT FROM
       (OLD.request_id, OLD.tenant_id, OLD.legal_entity_id, OLD.bank_account_id, OLD.action, OLD.target_request_id,
        OLD.restriction_type, OLD.currency_code, OLD.amount, OLD.excluded_by_bank, OLD.effective_from, OLD.effective_to,
        OLD.evidence_ref, OLD.reason, OLD.proposed_by_principal_id, OLD.proposed_at, OLD.request_key, OLD.request_hash) THEN
        RAISE EXCEPTION 'restriction request % is immutable; only its decision is recorded', OLD.request_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_bank_account_restriction_request
    BEFORE UPDATE OR DELETE ON bank_account_restriction_requests
    FOR EACH ROW EXECUTE FUNCTION guard_bank_account_restriction_request();

ALTER TABLE bank_account_restriction_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE bank_account_restriction_requests FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON bank_account_restriction_requests
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

-- A cash position's restricted amount is the governed sum from now on.
-- restrictions_unknown: an account in the position has no approved
-- attestation, so the figure is partial and cannot be published.
-- declared_restricted_amount: what the caller sent, kept as non-authoritative
-- metadata for the move to governed records (directive: "allow legacy values
-- only as non-authoritative draft metadata").
ALTER TABLE cash_position_snapshots
    ADD COLUMN restrictions_unknown BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN declared_restricted_amount NUMERIC;
-- A partial position is never authoritative: the store refuses to publish
-- one, and so does the database.
ALTER TABLE cash_position_snapshots
    ADD CONSTRAINT cash_position_published_restrictions_known
        CHECK (status <> 'PUBLISHED' OR NOT restrictions_unknown);

-- 000008's immutability rule, extended to the two new figures.
CREATE OR REPLACE FUNCTION reject_cash_position_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'cash_position_snapshots rows are never deleted';
    END IF;
    IF OLD.status = 'SUPERSEDED' THEN
        RAISE EXCEPTION 'cash position snapshot % is SUPERSEDED and can no longer be modified', OLD.snapshot_id;
    END IF;
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
        OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
        OR NEW.reporting_currency IS DISTINCT FROM OLD.reporting_currency
        OR NEW.as_of_timestamp IS DISTINCT FROM OLD.as_of_timestamp
        OR NEW.bank_balance IS DISTINCT FROM OLD.bank_balance
        OR NEW.restricted_amount IS DISTINCT FROM OLD.restricted_amount
        OR NEW.pending_ap_commitments IS DISTINCT FROM OLD.pending_ap_commitments
        OR NEW.payroll_obligations IS DISTINCT FROM OLD.payroll_obligations
        OR NEW.tax_liabilities IS DISTINCT FROM OLD.tax_liabilities
        OR NEW.available_cash IS DISTINCT FROM OLD.available_cash
        OR NEW.fx_rate_version IS DISTINCT FROM OLD.fx_rate_version
        OR NEW.account_breakdown IS DISTINCT FROM OLD.account_breakdown
        OR NEW.has_stale_component IS DISTINCT FROM OLD.has_stale_component
        OR NEW.restrictions_unknown IS DISTINCT FROM OLD.restrictions_unknown
        OR NEW.declared_restricted_amount IS DISTINCT FROM OLD.declared_restricted_amount
        OR NEW.calculated_by_principal_id IS DISTINCT FROM OLD.calculated_by_principal_id
        OR NEW.correlation_id IS DISTINCT FROM OLD.correlation_id
        OR NEW.created_at IS DISTINCT FROM OLD.created_at
    THEN
        RAISE EXCEPTION 'cash position snapshot % calculated figures are immutable once written', OLD.snapshot_id;
    END IF;
    IF OLD.superseded_by IS NOT NULL AND NEW.superseded_by IS DISTINCT FROM OLD.superseded_by THEN
        RAISE EXCEPTION 'cash position snapshot % is already superseded', OLD.snapshot_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
