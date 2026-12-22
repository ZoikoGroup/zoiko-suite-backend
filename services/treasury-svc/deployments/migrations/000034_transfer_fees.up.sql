-- Migration 000034: bounded transfer fees (tracker TR-15b Q5-Q7; CTO directive ZS-FIN-CTO-003). A transfer is approved
-- only under an ACTIVE fee policy (a finite cap) or certified zero-fee route covering its paying entity, bank, currency,
-- amount and charge bearer today; the approval records the policy, the cap and the maximum payer debit, which are fixed
-- from then on. The additional debit a payer-borne fee can cause is reserved with the principal (000034 changes nothing
-- about how the reservation is summed; the service does).
CREATE TABLE transfer_fee_policies (
    policy_id        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        VARCHAR(255) NOT NULL,
    legal_entity_id  VARCHAR(255) NOT NULL,
    source_bank_id   VARCHAR(100) NOT NULL,
    currency_code    VARCHAR(3) NOT NULL,
    fee_currency     VARCHAR(3) NOT NULL,
    amount_min       NUMERIC(20, 4) NOT NULL,
    amount_max       NUMERIC(20, 4) NOT NULL,
    charge_bearer    VARCHAR(3) NOT NULL,
    fee_method       VARCHAR(20) NOT NULL,
    max_fee          NUMERIC(20, 4) NOT NULL,
    effective_from   DATE NOT NULL,
    effective_to     DATE NOT NULL,
    evidence_ref     TEXT NOT NULL,
    contract_ref     VARCHAR(255) NOT NULL,
    covered_fee_types TEXT NOT NULL DEFAULT '',
    reason           TEXT NOT NULL,
    status           VARCHAR(20) NOT NULL DEFAULT 'PENDING_APPROVAL',
    request_key      TEXT NOT NULL,
    proposed_by      VARCHAR(128) NOT NULL,
    decided_by       VARCHAR(128),
    decided_at       TIMESTAMPTZ,
    decision_note    TEXT NOT NULL DEFAULT '',
    revoked_by       VARCHAR(128),
    revoked_at       TIMESTAMPTZ,
    revoke_reason    TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT fee_policy_bearer CHECK (charge_bearer IN ('OUR', 'SHA', 'BEN')),
    CONSTRAINT fee_policy_method CHECK (fee_method IN ('CAPPED', 'CERTIFIED_ZERO')),
    CONSTRAINT fee_policy_status CHECK (status IN ('PENDING_APPROVAL', 'ACTIVE', 'REJECTED', 'REVOKED')),
    CONSTRAINT fee_policy_fee_currency CHECK (fee_currency = currency_code),
    CONSTRAINT fee_policy_band CHECK (amount_min >= 0 AND amount_max > 0 AND amount_max >= amount_min),
    CONSTRAINT fee_policy_cap CHECK ((fee_method = 'CAPPED' AND max_fee > 0) OR (fee_method = 'CERTIFIED_ZERO' AND max_fee = 0)),
    CONSTRAINT fee_policy_window CHECK (effective_to >= effective_from),
    CONSTRAINT fee_policy_evidence CHECK (btrim(evidence_ref) <> '' AND btrim(contract_ref) <> '' AND btrim(reason) <> '' AND btrim(request_key) <> ''),
    CONSTRAINT fee_policy_zero_names_types CHECK (fee_method <> 'CERTIFIED_ZERO' OR btrim(covered_fee_types) <> ''),
    CONSTRAINT fee_policy_decided CHECK (
        (status = 'PENDING_APPROVAL' AND decided_by IS NULL AND decided_at IS NULL)
        OR (status <> 'PENDING_APPROVAL' AND btrim(decided_by) <> '' AND decided_at IS NOT NULL)),
    CONSTRAINT fee_policy_independent CHECK (decided_by IS NULL OR decided_by <> proposed_by),
    CONSTRAINT fee_policy_revoked CHECK (
        (status = 'REVOKED') = (revoked_at IS NOT NULL)
        AND (revoked_at IS NULL OR (btrim(revoked_by) <> '' AND btrim(revoke_reason) <> ''))),
    CONSTRAINT fee_policy_request_key_unique UNIQUE (tenant_id, request_key)
);

CREATE INDEX idx_fee_policy_lookup ON transfer_fee_policies (tenant_id, legal_entity_id, source_bank_id, currency_code, charge_bearer) WHERE status = 'ACTIVE';

CREATE FUNCTION guard_transfer_fee_policy() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'transfer_fee_policies rows are never deleted';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PENDING_APPROVAL' THEN
            RAISE EXCEPTION 'a fee policy starts PENDING_APPROVAL';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.policy_id, NEW.tenant_id, NEW.legal_entity_id, NEW.source_bank_id, NEW.currency_code, NEW.fee_currency, NEW.amount_min,
        NEW.amount_max, NEW.charge_bearer, NEW.fee_method, NEW.max_fee, NEW.effective_from, NEW.effective_to, NEW.evidence_ref,
        NEW.contract_ref, NEW.covered_fee_types, NEW.reason, NEW.request_key, NEW.proposed_by, NEW.created_at)
       IS DISTINCT FROM
       (OLD.policy_id, OLD.tenant_id, OLD.legal_entity_id, OLD.source_bank_id, OLD.currency_code, OLD.fee_currency, OLD.amount_min,
        OLD.amount_max, OLD.charge_bearer, OLD.fee_method, OLD.max_fee, OLD.effective_from, OLD.effective_to, OLD.evidence_ref,
        OLD.contract_ref, OLD.covered_fee_types, OLD.reason, OLD.request_key, OLD.proposed_by, OLD.created_at) THEN
        RAISE EXCEPTION 'a fee policy''s terms never change; propose a new one';
    END IF;
    IF NOT ((OLD.status = 'PENDING_APPROVAL' AND NEW.status IN ('ACTIVE', 'REJECTED')) OR (OLD.status = 'ACTIVE' AND NEW.status = 'REVOKED')) THEN
        RAISE EXCEPTION 'a fee policy cannot go from % to %', OLD.status, NEW.status;
    END IF;
    IF OLD.status = 'ACTIVE' AND (NEW.decided_by, NEW.decided_at, NEW.decision_note) IS DISTINCT FROM (OLD.decided_by, OLD.decided_at, OLD.decision_note) THEN
        RAISE EXCEPTION 'a fee policy''s decision never changes';
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_transfer_fee_policy
    BEFORE INSERT OR UPDATE OR DELETE ON transfer_fee_policies
    FOR EACH ROW EXECUTE FUNCTION guard_transfer_fee_policy();

ALTER TABLE transfer_fee_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE transfer_fee_policies FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON transfer_fee_policies
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

-- The transfer's charge bearer (the maker's choice) and the fee basis its approval fixed.
ALTER TABLE treasury_transfers
    ADD COLUMN charge_bearer          VARCHAR(3),
    ADD COLUMN fee_policy_id          UUID REFERENCES transfer_fee_policies (policy_id),
    ADD COLUMN fee_method             VARCHAR(20),
    ADD COLUMN max_fee                NUMERIC(20, 4),
    ADD COLUMN additional_payer_debit NUMERIC(20, 4) NOT NULL DEFAULT 0,
    ADD COLUMN max_payer_debit        NUMERIC(20, 4),
    ADD CONSTRAINT treasury_transfers_bearer_known CHECK (charge_bearer IS NULL OR charge_bearer IN ('OUR', 'SHA', 'BEN'));

-- The bearer is chosen while drafting. The move into APPROVED needs a bearer and an ACTIVE policy covering the transfer
-- today (entity, bank, currency, bearer, band, window), and fixes the cap and maximum payer debit from it; those are
-- never changed afterwards. Only that move is checked, so rows approved before keep their history.
CREATE FUNCTION guard_treasury_transfer_fee() RETURNS TRIGGER AS $$
DECLARE
    p RECORD;
    src_entity VARCHAR(255);
    src_bank VARCHAR(100);
    today DATE := (now() AT TIME ZONE 'UTC')::date;
    want_additional NUMERIC(20, 4);
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.fee_policy_id IS NOT NULL OR NEW.fee_method IS NOT NULL OR NEW.max_fee IS NOT NULL OR NEW.max_payer_debit IS NOT NULL OR NEW.additional_payer_debit <> 0 THEN
            RAISE EXCEPTION 'a transfer''s fee basis is recorded only at its approval';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.charge_bearer IS DISTINCT FROM OLD.charge_bearer AND OLD.status <> 'DRAFT' THEN
        RAISE EXCEPTION 'a transfer''s charge bearer changes only in DRAFT';
    END IF;
    IF NEW.status = 'APPROVED' AND OLD.status IS DISTINCT FROM 'APPROVED' THEN
        IF NEW.charge_bearer IS NULL THEN
            RAISE EXCEPTION 'a transfer without a charge bearer is not approved' USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_approved_bearer';
        END IF;
        SELECT * INTO p FROM transfer_fee_policies WHERE policy_id = NEW.fee_policy_id;
        SELECT legal_entity_id, bank_identifier INTO src_entity, src_bank FROM bank_accounts WHERE tenant_id = NEW.tenant_id AND bank_account_id = NEW.source_bank_account_id;
        IF p.policy_id IS NULL OR p.status <> 'ACTIVE' OR p.tenant_id <> NEW.tenant_id OR p.legal_entity_id <> src_entity OR p.source_bank_id <> src_bank
           OR p.currency_code <> NEW.currency_code OR p.charge_bearer <> NEW.charge_bearer OR NEW.amount < p.amount_min OR NEW.amount > p.amount_max
           OR today < p.effective_from OR today > p.effective_to THEN
            RAISE EXCEPTION 'no active fee policy covers this transfer' USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_approved_fee_policy';
        END IF;
        want_additional := CASE WHEN NEW.charge_bearer = 'BEN' THEN 0 ELSE p.max_fee END;
        IF NEW.fee_method IS DISTINCT FROM p.fee_method OR NEW.max_fee IS DISTINCT FROM p.max_fee OR NEW.additional_payer_debit IS DISTINCT FROM want_additional
           OR NEW.max_payer_debit IS DISTINCT FROM NEW.amount + want_additional THEN
            RAISE EXCEPTION 'the fee basis is not the policy''s cap and the maximum payer debit it implies' USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_approved_fee_basis';
        END IF;
    ELSIF (NEW.fee_policy_id, NEW.fee_method, NEW.max_fee, NEW.additional_payer_debit, NEW.max_payer_debit)
          IS DISTINCT FROM (OLD.fee_policy_id, OLD.fee_method, OLD.max_fee, OLD.additional_payer_debit, OLD.max_payer_debit) THEN
        RAISE EXCEPTION 'a transfer''s fee basis is recorded only at its approval';
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_treasury_transfer_fee
    BEFORE INSERT OR UPDATE ON treasury_transfers
    FOR EACH ROW EXECUTE FUNCTION guard_treasury_transfer_fee();
