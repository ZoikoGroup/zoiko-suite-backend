-- Destroys the renewal-notice markers (a later sweep would announce each due contract again) and the recorded
-- reference checks, and drops the clause link's version, deviation and risk columns. The clause links themselves stay.
BEGIN;

DROP INDEX IF EXISTS idx_legal_matters_contract_open;
DROP INDEX IF EXISTS idx_contracts_renewal_notice_due;
DROP POLICY IF EXISTS legal_matters_contract_expiry_scan ON legal_matters;
DROP TABLE IF EXISTS contract_reference_checks;
DROP TABLE IF EXISTS contract_renewal_notices;

-- Restore the 000023 guard before the guarded columns go.
CREATE OR REPLACE FUNCTION contract_ext_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME IN ('contract_approval_trail','contract_novations') THEN
        RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME = 'contract_parties' THEN
        IF OLD.ended_on IS NOT NULL THEN RAISE EXCEPTION 'contract_parties: an ended party is final'; END IF;
        IF NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.role IS DISTINCT FROM OLD.role
           OR NEW.name IS DISTINCT FROM OLD.name OR NEW.party_ref IS DISTINCT FROM OLD.party_ref
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'contract_parties: a party cannot be edited, only ended';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'contract_review_policies' THEN
        IF OLD.retired_at IS NOT NULL THEN RAISE EXCEPTION 'contract_review_policies: a retired policy is final'; END IF;
        IF NEW.contract_type IS DISTINCT FROM OLD.contract_type OR NEW.min_value IS DISTINCT FROM OLD.min_value
           OR NEW.review_kind IS DISTINCT FROM OLD.review_kind OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'contract_review_policies: a policy cannot be edited, only retired';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'contract_reviews' THEN
        IF OLD.status <> 'REQUESTED' THEN RAISE EXCEPTION 'contract_reviews: a decided review is final'; END IF;
        IF NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.review_kind IS DISTINCT FROM OLD.review_kind
           OR NEW.contract_version IS DISTINCT FROM OLD.contract_version OR NEW.requested_by IS DISTINCT FROM OLD.requested_by THEN
            RAISE EXCEPTION 'contract_reviews: only the decision can be written';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'contract_clauses' THEN
        IF OLD.removed_at IS NOT NULL THEN RAISE EXCEPTION 'contract_clauses: a removed link is final'; END IF;
        IF NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.clause_id IS DISTINCT FROM OLD.clause_id
           OR NEW.clause_version IS DISTINCT FROM OLD.clause_version OR NEW.clause_text_hash IS DISTINCT FROM OLD.clause_text_hash
           OR NEW.clause_check IS DISTINCT FROM OLD.clause_check OR NEW.linked_by IS DISTINCT FROM OLD.linked_by THEN
            RAISE EXCEPTION 'contract_clauses: a link cannot be edited, only removed';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP INDEX IF EXISTS idx_contract_clauses_risk;
ALTER TABLE contract_clauses DROP CONSTRAINT IF EXISTS ck_clause_risk;
ALTER TABLE contract_clauses DROP COLUMN IF EXISTS risk_check_reason;
ALTER TABLE contract_clauses DROP COLUMN IF EXISTS risk_check;
ALTER TABLE contract_clauses DROP COLUMN IF EXISTS risk_level;
ALTER TABLE contract_clauses DROP COLUMN IF EXISTS deviation;
ALTER TABLE contract_clauses DROP COLUMN IF EXISTS contract_version;

COMMIT;
