-- +migrate Up
BEGIN;

-- LEG-CTRL-002 / LEG-CTRL-011: an approved or executed instrument, and every stored version of it, is immutable
-- evidence. Until now this was enforced only in handler code (see the note in 000003). These triggers add the
-- database-level guard. The permitted transitions are exactly the ones the service performs:
--   * amend  (amended_at changes)  : title, description, counterparty_name, total_value, while EFFECTIVE
--   * renew  (renewed_at changes)  : effective_to, while EFFECTIVE
--   * terminate                    : effective_to moves with status -> TERMINATED
--   * novation                     : counterparty_id and counterparty_name together, while EFFECTIVE
--   * invalidate approval          : APPROVED -> DRAFT with the content unchanged
-- Everything else in the identity and terms of a contract that has left DRAFT/REVIEW is refused.

CREATE OR REPLACE FUNCTION contracts_immutability_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.status NOT IN ('DRAFT','REVIEW') THEN
            RAISE EXCEPTION 'contracts: a % contract is evidence and is never deleted', OLD.status
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        RETURN OLD;
    END IF;

    -- Identity never changes at any status.
    IF NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id OR NEW.contract_type IS DISTINCT FROM OLD.contract_type
       OR NEW.created_by IS DISTINCT FROM OLD.created_by OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        IF OLD.status NOT IN ('DRAFT','REVIEW') THEN
            RAISE EXCEPTION 'contracts: identity of a % contract is immutable', OLD.status
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;

    IF OLD.status IN ('DRAFT','REVIEW') THEN
        RETURN NEW;
    END IF;

    -- The version counter never goes backwards and the status never returns to a pre-approval state, except the
    -- approval invalidation APPROVED -> DRAFT.
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF NEW.status IN ('DRAFT','REVIEW') AND OLD.status <> 'APPROVED' THEN
            RAISE EXCEPTION 'contracts: illegal status change % -> %', OLD.status, NEW.status
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
        IF NEW.status = 'APPROVED' THEN
            RAISE EXCEPTION 'contracts: illegal status change % -> %', OLD.status, NEW.status
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;

    -- APPROVED -> DRAFT (approval invalidated) must leave the content as it was.
    -- Terms that are fixed once approved: currency, start date, and the fixed instrument fields below.
    IF NEW.currency IS DISTINCT FROM OLD.currency OR NEW.effective_from IS DISTINCT FROM OLD.effective_from
       OR (OLD.jurisdiction IS NOT NULL AND NEW.jurisdiction IS DISTINCT FROM OLD.jurisdiction)
       OR (OLD.template_id IS NOT NULL AND NEW.template_id IS DISTINCT FROM OLD.template_id) THEN
        RAISE EXCEPTION 'contracts: currency, start date, jurisdiction and template of a % contract are immutable', OLD.status
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;

    -- Execution evidence, once recorded, is not rewritten.
    IF (OLD.document_hash IS NOT NULL AND NEW.document_hash IS DISTINCT FROM OLD.document_hash)
       OR (OLD.executed_at IS NOT NULL AND NEW.executed_at IS DISTINCT FROM OLD.executed_at)
       OR (OLD.signed_by IS NOT NULL AND NEW.signed_by IS DISTINCT FROM OLD.signed_by)
       OR (OLD.document_vault_id IS NOT NULL AND OLD.status IN ('EXECUTED','EFFECTIVE','TERMINATED','EXPIRED','ARCHIVED')
           AND NEW.document_vault_id IS DISTINCT FROM OLD.document_vault_id) THEN
        RAISE EXCEPTION 'contracts: execution evidence of a % contract is immutable', OLD.status
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;

    -- The sealed approval digest is cleared only by invalidating the approval (APPROVED -> DRAFT).
    IF OLD.approved_document_hash IS NOT NULL AND NEW.approved_document_hash IS DISTINCT FROM OLD.approved_document_hash
       AND NOT (OLD.status = 'APPROVED' AND NEW.status = 'DRAFT') THEN
        RAISE EXCEPTION 'contracts: the approved document digest is sealed'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;

    -- Commercial terms.
    IF NEW.title IS DISTINCT FROM OLD.title OR NEW.description IS DISTINCT FROM OLD.description
       OR NEW.total_value IS DISTINCT FROM OLD.total_value THEN
        IF NOT (OLD.status = 'EFFECTIVE' AND NEW.amended_at IS DISTINCT FROM OLD.amended_at) THEN
            RAISE EXCEPTION 'contracts: title, description and value of a % contract change only by amendment', OLD.status
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;
    IF NEW.counterparty_id IS DISTINCT FROM OLD.counterparty_id THEN
        IF OLD.status <> 'EFFECTIVE' THEN
            RAISE EXCEPTION 'contracts: counterparty of a % contract changes only by novation while EFFECTIVE', OLD.status
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    ELSIF NEW.counterparty_name IS DISTINCT FROM OLD.counterparty_name THEN
        IF NOT (OLD.status = 'EFFECTIVE' AND NEW.amended_at IS DISTINCT FROM OLD.amended_at) THEN
            RAISE EXCEPTION 'contracts: counterparty name of a % contract changes only by amendment', OLD.status
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;
    IF NEW.effective_to IS DISTINCT FROM OLD.effective_to THEN
        IF NOT ((OLD.status = 'EFFECTIVE' AND NEW.renewed_at IS DISTINCT FROM OLD.renewed_at)
                OR (NEW.status = 'TERMINATED' AND OLD.status IS DISTINCT FROM 'TERMINATED')) THEN
            RAISE EXCEPTION 'contracts: end date of a % contract changes only by renewal or termination', OLD.status
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_contracts_immutability ON contracts;
CREATE TRIGGER trg_contracts_immutability BEFORE UPDATE OR DELETE ON contracts
    FOR EACH ROW EXECUTE FUNCTION contracts_immutability_guard();

-- Every stored version is an immutable snapshot: no update, no delete.
CREATE OR REPLACE FUNCTION contract_versions_immutability_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'contract_versions is append-only: a stored version is immutable; amend creates a new version'
        USING ERRCODE = 'integrity_constraint_violation';
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_contract_versions_immutability ON contract_versions;
CREATE TRIGGER trg_contract_versions_immutability BEFORE UPDATE OR DELETE ON contract_versions
    FOR EACH ROW EXECUTE FUNCTION contract_versions_immutability_guard();

COMMIT;
