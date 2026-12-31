-- CTO directive Q11: the execution gate stays mandatory, and a live e-signature provider is not the only lawful
-- execution method.
--
-- execution_policies is versioned DATA supplied by Legal/counsel: for a contract type x governing-law jurisdiction x
-- execution form it says which formalities are mandatory and what authority is needed. This service ships NO policy
-- rows: with none APPROVED for a contract, verified execution is blocked (execution_policy_required).
--
--   execution_form  PROVIDER_ESIGN            live provider e-signature (the existing record-execution path)
--                   EXTERNAL_ESIGN_EVIDENCE   evidence of an e-signature made outside this platform
--                   WET_INK_EVIDENCE          evidence of a wet-ink execution made outside this platform
--                   NO_SIGNATURE_PROFILE      agreement needing no signature, only a legally approved alternative
--                                             formation/evidence profile (profile_basis_ref + alternative evidence)
--   formalities     SIGNATURE, WITNESS, NOTARY, SEAL, QUALIFIED_SIGNATURE: mandatory, never waivable
--
-- A policy is DRAFT -> APPROVED (by someone other than its author) -> RETIRED. Content is immutable; a change is a new
-- policy_version of the same policy_key. Only one APPROVED policy exists per (type, jurisdiction, form).
--
-- External evidence is submitted (contract_execution_submissions: EXECUTION_EVIDENCE_SUBMITTED), then independently
-- reviewed (contract_execution_reviews, append-only; reviewer must differ from the submitter). ACCEPT records the
-- execution with provenance (contract_execution_records, one per contract, never updated). Approved, signed,
-- executed and effective stay separate: nothing here sets effective_from; the existing model sets
-- contracts.status/effective_at when execution is recorded and that derivation is unchanged.
BEGIN;

CREATE TABLE IF NOT EXISTS execution_policies (
    policy_id                    TEXT        NOT NULL,
    tenant_id                    TEXT        NOT NULL,
    policy_key                   TEXT        NOT NULL,
    policy_version               INT         NOT NULL,
    contract_type                TEXT        NOT NULL,
    jurisdiction                 TEXT        NOT NULL,
    execution_form               TEXT        NOT NULL,
    required_formalities         TEXT[]      NOT NULL DEFAULT '{}',
    alternative_evidence_required TEXT[]     NOT NULL DEFAULT '{}',
    authority_requirement        TEXT        NOT NULL,
    profile_basis_ref            TEXT,
    legal_source_ref             TEXT        NOT NULL,
    effective_from               DATE        NOT NULL,
    effective_to                 DATE,
    status                       TEXT        NOT NULL DEFAULT 'DRAFT',
    authored_by                  TEXT        NOT NULL,
    authored_at                  TIMESTAMPTZ NOT NULL DEFAULT now(),
    approved_by                  TEXT,
    approved_at                  TIMESTAMPTZ,
    approval_note                TEXT,
    retired_by                   TEXT,
    retired_at                   TIMESTAMPTZ,
    retirement_reason            TEXT,
    row_version                  BIGINT      NOT NULL DEFAULT 1,
    updated_at                   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (policy_id, tenant_id),
    CONSTRAINT uq_execution_policy_version UNIQUE (tenant_id, policy_key, policy_version),
    CONSTRAINT ck_ep_form CHECK (execution_form IN ('PROVIDER_ESIGN','EXTERNAL_ESIGN_EVIDENCE','WET_INK_EVIDENCE','NO_SIGNATURE_PROFILE')),
    CONSTRAINT ck_ep_status CHECK (status IN ('DRAFT','APPROVED','RETIRED')),
    CONSTRAINT ck_ep_formalities CHECK (required_formalities <@ ARRAY['SIGNATURE','WITNESS','NOTARY','SEAL','QUALIFIED_SIGNATURE']::text[]),
    CONSTRAINT ck_ep_authority CHECK (authority_requirement IN ('PLATFORM_SIGNER_AUTHORITY','EVIDENCED_CAPACITY')),
    CONSTRAINT ck_ep_window CHECK (effective_to IS NULL OR effective_to >= effective_from),
    CONSTRAINT ck_ep_legal_source CHECK (btrim(legal_source_ref) <> ''),
    -- A form that needs a signature must say which formalities are mandatory; the no-signature profile must be
    -- legally approved (basis) and name the alternative evidence that stands in for a signature.
    CONSTRAINT ck_ep_form_content CHECK (
        (execution_form = 'NO_SIGNATURE_PROFILE' AND COALESCE(btrim(profile_basis_ref),'') <> '' AND cardinality(alternative_evidence_required) > 0)
        OR (execution_form <> 'NO_SIGNATURE_PROFILE' AND cardinality(required_formalities) > 0 AND cardinality(alternative_evidence_required) = 0 AND profile_basis_ref IS NULL)),
    CONSTRAINT ck_ep_maker_checker CHECK (approved_by IS NULL OR approved_by <> authored_by),
    CONSTRAINT ck_ep_approved CHECK (status <> 'APPROVED' OR (approved_by IS NOT NULL AND approved_at IS NOT NULL)),
    CONSTRAINT ck_ep_retired CHECK (status <> 'RETIRED' OR (retired_by IS NOT NULL AND retired_at IS NOT NULL AND COALESCE(btrim(retirement_reason),'') <> ''))
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_execution_policies_one_approved
    ON execution_policies (tenant_id, contract_type, jurisdiction, execution_form) WHERE status = 'APPROVED';
CREATE INDEX IF NOT EXISTS idx_execution_policies_match ON execution_policies (tenant_id, contract_type, jurisdiction, status);

CREATE OR REPLACE FUNCTION execution_policy_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'execution_policies rows are never deleted';
    END IF;
    IF NEW.policy_id IS DISTINCT FROM OLD.policy_id OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.policy_key IS DISTINCT FROM OLD.policy_key OR NEW.policy_version IS DISTINCT FROM OLD.policy_version
       OR NEW.contract_type IS DISTINCT FROM OLD.contract_type OR NEW.jurisdiction IS DISTINCT FROM OLD.jurisdiction
       OR NEW.execution_form IS DISTINCT FROM OLD.execution_form
       OR NEW.required_formalities IS DISTINCT FROM OLD.required_formalities
       OR NEW.alternative_evidence_required IS DISTINCT FROM OLD.alternative_evidence_required
       OR NEW.authority_requirement IS DISTINCT FROM OLD.authority_requirement
       OR NEW.profile_basis_ref IS DISTINCT FROM OLD.profile_basis_ref OR NEW.legal_source_ref IS DISTINCT FROM OLD.legal_source_ref
       OR NEW.effective_from IS DISTINCT FROM OLD.effective_from OR NEW.effective_to IS DISTINCT FROM OLD.effective_to
       OR NEW.authored_by IS DISTINCT FROM OLD.authored_by OR NEW.authored_at IS DISTINCT FROM OLD.authored_at THEN
        RAISE EXCEPTION 'execution_policies: policy content is immutable; publish a new policy_version';
    END IF;
    IF NOT ((OLD.status = 'DRAFT' AND NEW.status IN ('APPROVED','RETIRED'))
         OR (OLD.status = 'APPROVED' AND NEW.status = 'RETIRED')) THEN
        RAISE EXCEPTION 'execution_policies: illegal status change % -> %', OLD.status, NEW.status;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_execution_policies_guard ON execution_policies;
CREATE TRIGGER trg_execution_policies_guard BEFORE UPDATE OR DELETE ON execution_policies
    FOR EACH ROW EXECUTE FUNCTION execution_policy_guard();
-- Own bump function (not bump_row_version of 000024), so 000024 can still be rolled back on its own.
CREATE OR REPLACE FUNCTION execution_policy_bump_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_execution_policies_bump ON execution_policies;
CREATE TRIGGER trg_execution_policies_bump BEFORE UPDATE ON execution_policies
    FOR EACH ROW EXECUTE FUNCTION execution_policy_bump_version();

-- Submissions of external execution evidence. Content is immutable; the status moves once, from
-- EXECUTION_EVIDENCE_SUBMITTED to ACCEPTED or REJECTED, by the review below.
CREATE TABLE IF NOT EXISTS contract_execution_submissions (
    submission_id                TEXT        NOT NULL,
    tenant_id                    TEXT        NOT NULL,
    contract_id                  TEXT        NOT NULL,
    legal_entity_id              TEXT        NOT NULL,
    contract_version             INT         NOT NULL,
    policy_id                    TEXT        NOT NULL,
    policy_key                   TEXT        NOT NULL,
    policy_version               INT         NOT NULL,
    execution_form               TEXT        NOT NULL,
    evidence_artefacts           JSONB       NOT NULL,
    document_hash                TEXT,
    signatories                  JSONB       NOT NULL DEFAULT '[]',
    signatory_principal_id       TEXT,
    executed_on                  DATE        NOT NULL,
    formalities_satisfied        TEXT[]      NOT NULL DEFAULT '{}',
    alternative_evidence_satisfied TEXT[]    NOT NULL DEFAULT '{}',
    evidence_check               TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    note                         TEXT,
    submitted_by                 TEXT        NOT NULL,
    submitted_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    status                       TEXT        NOT NULL DEFAULT 'EXECUTION_EVIDENCE_SUBMITTED',
    PRIMARY KEY (submission_id, tenant_id),
    FOREIGN KEY (contract_id, tenant_id) REFERENCES contracts (contract_id, tenant_id),
    CONSTRAINT ck_ces_form CHECK (execution_form IN ('EXTERNAL_ESIGN_EVIDENCE','WET_INK_EVIDENCE','NO_SIGNATURE_PROFILE')),
    CONSTRAINT ck_ces_status CHECK (status IN ('EXECUTION_EVIDENCE_SUBMITTED','EXECUTION_EVIDENCE_ACCEPTED','EXECUTION_EVIDENCE_REJECTED')),
    CONSTRAINT ck_ces_check CHECK (evidence_check IN ('VERIFIED','NOT_CHECKED')),
    CONSTRAINT ck_ces_artefacts CHECK (jsonb_typeof(evidence_artefacts) = 'array' AND jsonb_array_length(evidence_artefacts) > 0)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_ces_one_pending ON contract_execution_submissions (tenant_id, contract_id)
    WHERE status = 'EXECUTION_EVIDENCE_SUBMITTED';
CREATE INDEX IF NOT EXISTS idx_ces_contract ON contract_execution_submissions (tenant_id, contract_id, submitted_at);

CREATE OR REPLACE FUNCTION contract_execution_submission_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'contract_execution_submissions rows are never deleted';
    END IF;
    IF to_jsonb(NEW) - 'status' IS DISTINCT FROM to_jsonb(OLD) - 'status' THEN
        RAISE EXCEPTION 'contract_execution_submissions: submitted evidence is immutable';
    END IF;
    IF NOT (OLD.status = 'EXECUTION_EVIDENCE_SUBMITTED' AND NEW.status IN ('EXECUTION_EVIDENCE_ACCEPTED','EXECUTION_EVIDENCE_REJECTED')) THEN
        RAISE EXCEPTION 'contract_execution_submissions: illegal status change % -> %', OLD.status, NEW.status;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_ces_guard ON contract_execution_submissions;
CREATE TRIGGER trg_ces_guard BEFORE UPDATE OR DELETE ON contract_execution_submissions
    FOR EACH ROW EXECUTE FUNCTION contract_execution_submission_guard();

-- Independent review of a submission: append-only. The reviewer must not be the submitter (nor the platform
-- signatory named in the submission); the database enforces it as well as the service.
CREATE TABLE IF NOT EXISTS contract_execution_reviews (
    review_id      TEXT        NOT NULL,
    tenant_id      TEXT        NOT NULL,
    submission_id  TEXT        NOT NULL,
    contract_id    TEXT        NOT NULL,
    decision       TEXT        NOT NULL,
    reviewed_by    TEXT        NOT NULL,
    reviewed_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    note           TEXT,
    PRIMARY KEY (review_id, tenant_id),
    CONSTRAINT uq_cer_one_per_submission UNIQUE (tenant_id, submission_id),
    FOREIGN KEY (submission_id, tenant_id) REFERENCES contract_execution_submissions (submission_id, tenant_id),
    CONSTRAINT ck_cer_decision CHECK (decision IN ('ACCEPT','REJECT')),
    CONSTRAINT ck_cer_reject_note CHECK (decision <> 'REJECT' OR COALESCE(btrim(note),'') <> '')
);
CREATE OR REPLACE FUNCTION contract_execution_review_guard() RETURNS trigger AS $$
DECLARE s RECORD;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'contract_execution_reviews is append-only';
    END IF;
    SELECT submitted_by, signatory_principal_id INTO s FROM contract_execution_submissions
     WHERE submission_id = NEW.submission_id AND tenant_id = NEW.tenant_id;
    IF s.submitted_by = NEW.reviewed_by OR s.signatory_principal_id = NEW.reviewed_by THEN
        RAISE EXCEPTION 'contract_execution_reviews: the reviewer must be independent of the submitter and the signatory';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_cer_guard ON contract_execution_reviews;
CREATE TRIGGER trg_cer_guard BEFORE INSERT OR UPDATE OR DELETE ON contract_execution_reviews
    FOR EACH ROW EXECUTE FUNCTION contract_execution_review_guard();

-- How a contract came to be executed (one row, written in the transaction that records the execution, never updated).
CREATE TABLE IF NOT EXISTS contract_execution_records (
    contract_id          TEXT        NOT NULL,
    tenant_id            TEXT        NOT NULL,
    execution_method     TEXT        NOT NULL,
    policy_id            TEXT        NOT NULL,
    policy_key           TEXT        NOT NULL,
    policy_version       INT         NOT NULL,
    submission_id        TEXT,
    evidence_artefacts   JSONB       NOT NULL DEFAULT '[]',
    executed_on_stated   DATE,
    recorded_by          TEXT        NOT NULL,
    reviewed_by          TEXT,
    recorded_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (contract_id, tenant_id),
    FOREIGN KEY (contract_id, tenant_id) REFERENCES contracts (contract_id, tenant_id),
    CONSTRAINT ck_cexr_method CHECK (execution_method IN ('PROVIDER_ESIGN','EXTERNAL_ESIGN_EVIDENCE','WET_INK_EVIDENCE','NO_SIGNATURE_PROFILE')),
    CONSTRAINT ck_cexr_review CHECK (execution_method = 'PROVIDER_ESIGN' OR (submission_id IS NOT NULL AND reviewed_by IS NOT NULL AND executed_on_stated IS NOT NULL))
);
CREATE OR REPLACE FUNCTION contract_execution_record_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'contract_execution_records is append-only';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_cexr_guard ON contract_execution_records;
CREATE TRIGGER trg_cexr_guard BEFORE UPDATE OR DELETE ON contract_execution_records
    FOR EACH ROW EXECUTE FUNCTION contract_execution_record_guard();

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['execution_policies','contract_execution_submissions','contract_execution_reviews','contract_execution_records'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t || '_tenant_isolation', t);
    END LOOP;
END $$;

COMMIT;
