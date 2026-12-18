-- Legal and commercial, phase 2.
--
--   contract_renewal_notices   one row per (contract, end date) once the renewal-notice-due event was written, so the
--                              sweep announces each contract once per end date and a renewal to a later date is
--                              announced again. Append-only. It is a separate table on purpose: announcing a notice
--                              never touches the contract row, its version or its row_version.
--   contract_reference_checks  what each reference a contract carries (template_id, document_vault_id, jurisdiction)
--                              was found to be when it was recorded: VERIFIED, MISMATCH or NOT_CHECKED with a
--                              reason. Append-only history; the latest row per reference kind is the current one.
--                              NOT_CHECKED is never upgraded to VERIFIED by anything but a fresh, successful check.
--   contract_clauses           (existing links) now also say which contract version the clause was linked at,
--                              whether the use deviates from the standard clause, and the clause's risk level when
--                              clause-template-svc stated it (risk_check VERIFIED), else NOT_CHECKED.
--
-- The expiry/renewal sweep finds due contracts across tenants only through SELECT-only policies (it names itself
-- with app.contract_expiry); it also needs to see linked legal matters, so a contract that is under dispute (a
-- linked matter that is not closed or archived) is left alone. Every write happens in the contract's own tenant.
BEGIN;

-- ---- renewal notices ----
CREATE TABLE IF NOT EXISTS contract_renewal_notices (
    notice_id           TEXT        NOT NULL,
    tenant_id           TEXT        NOT NULL,
    contract_id         TEXT        NOT NULL,
    legal_entity_id     TEXT        NOT NULL,
    end_date            DATE        NOT NULL,
    renewal_notice_days INTEGER     NOT NULL,
    auto_renew          BOOLEAN     NOT NULL,
    notified_by         TEXT        NOT NULL,
    notified_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (notice_id, tenant_id),
    CONSTRAINT uk_contract_renewal_notice UNIQUE (tenant_id, contract_id, end_date)
);

-- ---- reference checks ----
CREATE TABLE IF NOT EXISTS contract_reference_checks (
    check_id        TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    contract_id     TEXT        NOT NULL,
    legal_entity_id TEXT        NOT NULL,
    ref_kind        TEXT        NOT NULL,
    ref_value       TEXT        NOT NULL,
    status          TEXT        NOT NULL,
    reason          TEXT,
    checked_by      TEXT        NOT NULL,
    checked_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (check_id, tenant_id),
    CONSTRAINT ck_ref_kind   CHECK (ref_kind IN ('TEMPLATE','DOCUMENT_VAULT','JURISDICTION')),
    CONSTRAINT ck_ref_status CHECK (status IN ('VERIFIED','MISMATCH','NOT_CHECKED')),
    -- A check that could not be made, or failed, always says why.
    CONSTRAINT ck_ref_reason CHECK (status = 'VERIFIED' OR COALESCE(reason, '') <> '')
);
CREATE INDEX IF NOT EXISTS idx_contract_reference_checks ON contract_reference_checks (tenant_id, contract_id, ref_kind, checked_at DESC);

-- ---- clause link: version, deviation, risk ----
ALTER TABLE contract_clauses ADD COLUMN IF NOT EXISTS contract_version   INTEGER;
ALTER TABLE contract_clauses ADD COLUMN IF NOT EXISTS deviation          BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE contract_clauses ADD COLUMN IF NOT EXISTS risk_level         TEXT;
ALTER TABLE contract_clauses ADD COLUMN IF NOT EXISTS risk_check         TEXT    NOT NULL DEFAULT 'NOT_CHECKED';
ALTER TABLE contract_clauses ADD COLUMN IF NOT EXISTS risk_check_reason  TEXT;
ALTER TABLE contract_clauses DROP CONSTRAINT IF EXISTS ck_clause_risk;
ALTER TABLE contract_clauses ADD CONSTRAINT ck_clause_risk CHECK (
    risk_check IN ('NOT_CHECKED','VERIFIED')
    AND (risk_level IS NULL OR risk_level IN ('LOW','MEDIUM','HIGH','CRITICAL'))
    -- A risk level is only ever present when the clause service stated it.
    AND ((risk_check = 'VERIFIED') = (risk_level IS NOT NULL)));
CREATE INDEX IF NOT EXISTS idx_contract_clauses_risk ON contract_clauses (tenant_id, contract_id)
    WHERE removed_at IS NULL AND risk_level IN ('HIGH','CRITICAL');

-- ---- guard: contract_clauses links stay immutable apart from removal; the new tables are append-only ----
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
           OR NEW.clause_check IS DISTINCT FROM OLD.clause_check OR NEW.linked_by IS DISTINCT FROM OLD.linked_by
           OR NEW.contract_version IS DISTINCT FROM OLD.contract_version OR NEW.deviation IS DISTINCT FROM OLD.deviation
           OR NEW.risk_level IS DISTINCT FROM OLD.risk_level OR NEW.risk_check IS DISTINCT FROM OLD.risk_check
           OR NEW.risk_check_reason IS DISTINCT FROM OLD.risk_check_reason THEN
            RAISE EXCEPTION 'contract_clauses: a link cannot be edited, only removed';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['contract_renewal_notices','contract_reference_checks'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%s_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%s_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION contract_ext_guard()', t, t);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))',
            t || '_tenant_isolation', t);
    END LOOP;
END $$;

-- ---- sweep scan policies (SELECT only; the sweep names itself with app.contract_expiry) ----
DROP POLICY IF EXISTS contract_renewal_notices_scan ON contract_renewal_notices;
CREATE POLICY contract_renewal_notices_scan ON contract_renewal_notices FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.contract_expiry', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS legal_matters_contract_expiry_scan ON legal_matters;
CREATE POLICY legal_matters_contract_expiry_scan ON legal_matters FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.contract_expiry', true), ''), 'false') = 'true');

-- The renewal-notice claim query: effective contracts with an end date and a notice period.
CREATE INDEX IF NOT EXISTS idx_contracts_renewal_notice_due
    ON contracts (effective_to)
    WHERE status = 'EFFECTIVE' AND effective_to IS NOT NULL AND renewal_notice_days IS NOT NULL;
-- The dispute check: a matter that names a contract.
CREATE INDEX IF NOT EXISTS idx_legal_matters_contract_open
    ON legal_matters (tenant_id, contract_id)
    WHERE contract_id IS NOT NULL AND status NOT IN ('CLOSED','ARCHIVED');

COMMIT;
