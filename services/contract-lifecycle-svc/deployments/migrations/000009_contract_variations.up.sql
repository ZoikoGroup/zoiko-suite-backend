-- Contract variations: a proposed change to an EFFECTIVE contract, kept apart from
-- the change itself so that requested, approved and applied are three facts.
--
-- PROPOSED   raised, awaiting a decision
-- APPROVED   accepted by a principal other than the proposer; nothing has changed yet
-- REJECTED   not accepted (final)
-- WITHDRAWN  closed by its proposer before a decision (final)
-- APPLIED    the approved change was written to the contract (final)
--
-- The proposed values mirror what POST /{id}/amend can change. base_version is the
-- contract version the proposal was written against: applying refuses if the
-- contract has moved on, so a stale proposal cannot overwrite a newer term.
-- patch_hash is a digest of the proposed values, for comparing what was approved
-- with what was applied.
BEGIN;

CREATE TABLE IF NOT EXISTS contract_variations (
    variation_id             TEXT          NOT NULL,
    contract_id              TEXT          NOT NULL,
    tenant_id                TEXT          NOT NULL,
    legal_entity_id          TEXT          NOT NULL,
    reason                   TEXT          NOT NULL,
    base_version             INTEGER       NOT NULL,
    proposed_title           TEXT,
    proposed_description     TEXT,
    proposed_counterparty    TEXT,
    proposed_total_value     NUMERIC(18,2) CHECK (proposed_total_value IS NULL OR proposed_total_value > 0),
    patch_hash               TEXT          NOT NULL,
    status                   TEXT          NOT NULL DEFAULT 'PROPOSED'
                             CHECK (status IN ('PROPOSED', 'APPROVED', 'REJECTED', 'WITHDRAWN', 'APPLIED')),
    proposed_by              TEXT          NOT NULL,
    proposed_at              TIMESTAMPTZ   NOT NULL DEFAULT now(),
    decided_by               TEXT,
    decided_at               TIMESTAMPTZ,
    decision_note            TEXT,
    applied_by               TEXT,
    applied_at               TIMESTAMPTZ,
    applied_contract_version INTEGER,
    PRIMARY KEY (variation_id, tenant_id),
    FOREIGN KEY (contract_id, tenant_id) REFERENCES contracts (contract_id, tenant_id),
    CHECK (proposed_title IS NOT NULL OR proposed_description IS NOT NULL
           OR proposed_counterparty IS NOT NULL OR proposed_total_value IS NOT NULL)
);

ALTER TABLE contract_variations ENABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS contract_variations_tenant_isolation ON contract_variations;
CREATE POLICY contract_variations_tenant_isolation ON contract_variations
    USING (tenant_id = current_setting('app.tenant_id', true));

CREATE INDEX IF NOT EXISTS idx_contract_variations_contract
    ON contract_variations (tenant_id, contract_id, status);

COMMIT;
