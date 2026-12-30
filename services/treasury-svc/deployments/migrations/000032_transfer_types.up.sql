-- Migration 000032: governed transfer types and the treasury type register (tracker TR-15b; CTO directive
-- ZS-FIN-CTO-003 Q1/Q2). Every type is OFF until a legal entity's enablement is proposed with its evidence and approved
-- by someone else; POOLING, DEPOSIT_PLACEMENT and DEBT_REPAYMENT cannot be enabled at all. A transfer is approved only
-- with a type enabled for its paying entity (and, for INTERCOMPANY_FUNDING, its receiving entity too); the approval
-- records which enablements it relied on, so revoking one stops the transfer being released.
CREATE TABLE transfer_type_enablements (
    enablement_id   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       VARCHAR(255) NOT NULL,
    legal_entity_id VARCHAR(255) NOT NULL,
    transfer_type   VARCHAR(32) NOT NULL,
    version         INT NOT NULL,
    status          VARCHAR(20) NOT NULL DEFAULT 'PENDING_APPROVAL',
    evidence_ref    TEXT NOT NULL,
    reason          TEXT NOT NULL,
    request_key     TEXT NOT NULL,
    proposed_by     VARCHAR(128) NOT NULL,
    decided_by      VARCHAR(128),
    decided_at      TIMESTAMPTZ,
    decision_note   TEXT NOT NULL DEFAULT '',
    revoked_by      VARCHAR(128),
    revoked_at      TIMESTAMPTZ,
    revoke_reason   TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT type_enablement_enableable CHECK (transfer_type IN ('SWEEP', 'INTERCOMPANY_FUNDING')),
    CONSTRAINT type_enablement_status_known CHECK (status IN ('PENDING_APPROVAL', 'ACTIVE', 'REJECTED', 'REVOKED')),
    CONSTRAINT type_enablement_evidence CHECK (btrim(evidence_ref) <> '' AND btrim(reason) <> '' AND btrim(request_key) <> '' AND version >= 1),
    CONSTRAINT type_enablement_decided CHECK (
        (status = 'PENDING_APPROVAL' AND decided_by IS NULL AND decided_at IS NULL)
        OR (status <> 'PENDING_APPROVAL' AND btrim(decided_by) <> '' AND decided_at IS NOT NULL)),
    CONSTRAINT type_enablement_independent CHECK (decided_by IS NULL OR decided_by <> proposed_by),
    CONSTRAINT type_enablement_revoked CHECK (
        (status = 'REVOKED') = (revoked_at IS NOT NULL)
        AND (revoked_at IS NULL OR (btrim(revoked_by) <> '' AND btrim(revoke_reason) <> ''))),
    CONSTRAINT type_enablement_version_unique UNIQUE (tenant_id, legal_entity_id, transfer_type, version),
    CONSTRAINT type_enablement_request_key_unique UNIQUE (tenant_id, request_key)
);

-- At most one pending change and one active enablement per entity and type.
CREATE UNIQUE INDEX uq_type_enablement_pending ON transfer_type_enablements (tenant_id, legal_entity_id, transfer_type) WHERE status = 'PENDING_APPROVAL';
CREATE UNIQUE INDEX uq_type_enablement_active ON transfer_type_enablements (tenant_id, legal_entity_id, transfer_type) WHERE status = 'ACTIVE';

CREATE FUNCTION guard_transfer_type_enablement() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'transfer_type_enablements rows are never deleted';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PENDING_APPROVAL' THEN
            RAISE EXCEPTION 'a transfer type enablement starts PENDING_APPROVAL';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.enablement_id, NEW.tenant_id, NEW.legal_entity_id, NEW.transfer_type, NEW.version, NEW.evidence_ref, NEW.reason,
        NEW.request_key, NEW.proposed_by, NEW.created_at)
       IS DISTINCT FROM
       (OLD.enablement_id, OLD.tenant_id, OLD.legal_entity_id, OLD.transfer_type, OLD.version, OLD.evidence_ref, OLD.reason,
        OLD.request_key, OLD.proposed_by, OLD.created_at) THEN
        RAISE EXCEPTION 'a transfer type enablement''s proposal never changes';
    END IF;
    IF NOT (
        (OLD.status = 'PENDING_APPROVAL' AND NEW.status IN ('ACTIVE', 'REJECTED'))
        OR (OLD.status = 'ACTIVE' AND NEW.status = 'REVOKED')) THEN
        RAISE EXCEPTION 'a transfer type enablement cannot go from % to %', OLD.status, NEW.status;
    END IF;
    IF OLD.status = 'ACTIVE' AND (NEW.decided_by, NEW.decided_at, NEW.decision_note) IS DISTINCT FROM (OLD.decided_by, OLD.decided_at, OLD.decision_note) THEN
        RAISE EXCEPTION 'a transfer type enablement''s decision never changes';
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_transfer_type_enablement
    BEFORE INSERT OR UPDATE OR DELETE ON transfer_type_enablements
    FOR EACH ROW EXECUTE FUNCTION guard_transfer_type_enablement();

ALTER TABLE transfer_type_enablements ENABLE ROW LEVEL SECURITY;
ALTER TABLE transfer_type_enablements FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON transfer_type_enablements
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

-- The transfer's type and the enablements its approval relied on.
ALTER TABLE treasury_transfers
    ADD COLUMN transfer_type VARCHAR(32),
    ADD COLUMN source_type_enablement_id UUID REFERENCES transfer_type_enablements (enablement_id),
    ADD COLUMN target_type_enablement_id UUID REFERENCES transfer_type_enablements (enablement_id),
    ADD CONSTRAINT treasury_transfers_type_known
        CHECK (transfer_type IS NULL OR transfer_type IN ('SWEEP', 'INTERCOMPANY_FUNDING', 'POOLING', 'DEPOSIT_PLACEMENT', 'DEBT_REPAYMENT'));

-- Approval needs the type, enabled (ACTIVE) for the paying entity, and for the receiving entity of INTERCOMPANY_FUNDING;
-- the type fits the accounts (SWEEP within one entity, INTERCOMPANY_FUNDING across two). Only the move into APPROVED is
-- checked, so legacy untyped rows already past it keep receiving settlement and returns. The type changes only in DRAFT.
CREATE FUNCTION guard_treasury_transfer_type() RETURNS TRIGGER AS $$
DECLARE
    src_entity VARCHAR(255);
    tgt_entity VARCHAR(255);
    e RECORD;
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.transfer_type IS DISTINCT FROM OLD.transfer_type AND OLD.status <> 'DRAFT' THEN
        RAISE EXCEPTION 'a transfer''s type changes only in DRAFT';
    END IF;
    IF TG_OP = 'UPDATE' AND NEW.status = 'APPROVED' AND OLD.status IS DISTINCT FROM 'APPROVED' THEN
        IF NEW.transfer_type IS NULL THEN
            RAISE EXCEPTION 'an untyped transfer is not approved' USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_approved_typed';
        END IF;
        IF (NEW.transfer_type = 'SWEEP' AND NEW.is_cross_entity) OR (NEW.transfer_type = 'INTERCOMPANY_FUNDING' AND NOT NEW.is_cross_entity)
           OR NEW.transfer_type NOT IN ('SWEEP', 'INTERCOMPANY_FUNDING') THEN
            RAISE EXCEPTION 'the transfer type % does not fit the accounts or cannot be enabled', NEW.transfer_type;
        END IF;
        SELECT legal_entity_id INTO src_entity FROM bank_accounts WHERE tenant_id = NEW.tenant_id AND bank_account_id = NEW.source_bank_account_id;
        SELECT legal_entity_id INTO tgt_entity FROM bank_accounts WHERE tenant_id = NEW.tenant_id AND bank_account_id = NEW.target_bank_account_id;
        SELECT tenant_id, legal_entity_id, transfer_type, status INTO e FROM transfer_type_enablements WHERE enablement_id = NEW.source_type_enablement_id;
        IF e.status IS DISTINCT FROM 'ACTIVE' OR e.tenant_id <> NEW.tenant_id OR e.legal_entity_id <> src_entity OR e.transfer_type <> NEW.transfer_type THEN
            RAISE EXCEPTION 'the transfer type is not enabled for the paying entity' USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_approved_type_enabled';
        END IF;
        IF NEW.transfer_type = 'INTERCOMPANY_FUNDING' THEN
            SELECT tenant_id, legal_entity_id, transfer_type, status INTO e FROM transfer_type_enablements WHERE enablement_id = NEW.target_type_enablement_id;
            IF e.status IS DISTINCT FROM 'ACTIVE' OR e.tenant_id <> NEW.tenant_id OR e.legal_entity_id <> tgt_entity OR e.transfer_type <> NEW.transfer_type THEN
                RAISE EXCEPTION 'the transfer type is not enabled for the receiving entity' USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_approved_type_enabled';
            END IF;
        ELSIF NEW.target_type_enablement_id IS NOT NULL THEN
            RAISE EXCEPTION 'a SWEEP relies on its paying entity''s enablement only';
        END IF;
    END IF;
    IF TG_OP = 'UPDATE' AND (NEW.source_type_enablement_id, NEW.target_type_enablement_id) IS DISTINCT FROM (OLD.source_type_enablement_id, OLD.target_type_enablement_id)
       AND NOT (NEW.status = 'APPROVED' AND OLD.status IS DISTINCT FROM 'APPROVED') THEN
        RAISE EXCEPTION 'the enablements a transfer relied on are recorded only at its approval';
    END IF;
    IF TG_OP = 'INSERT' AND (NEW.source_type_enablement_id IS NOT NULL OR NEW.target_type_enablement_id IS NOT NULL) THEN
        RAISE EXCEPTION 'the enablements a transfer relied on are recorded only at its approval';
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_treasury_transfer_type
    BEFORE INSERT OR UPDATE ON treasury_transfers
    FOR EACH ROW EXECUTE FUNCTION guard_treasury_transfer_type();
