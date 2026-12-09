-- Contract deviations: departures from standard clause language raised against
-- one contract. The contract execution gate (handler.RecordExecution) refuses to
-- record execution while any deviation is neither CLEARED nor WITHDRAWN.
--
-- OPEN       raised, awaiting a decision
-- CLEARED    accepted by a principal other than the one who raised it
-- REJECTED   not accepted; still blocks until the language changes and the
--            raiser WITHDRAWs it
-- WITHDRAWN  closed by its raiser (the deviation no longer applies)
--
-- clause_id and deviation_rule_id are opaque references into clause-template-svc;
-- this service does not validate them (there is no contract-to-clause link yet).
BEGIN;

CREATE TABLE IF NOT EXISTS contract_deviations (
    deviation_id      TEXT        NOT NULL,
    contract_id       TEXT        NOT NULL,
    tenant_id         TEXT        NOT NULL,
    legal_entity_id   TEXT        NOT NULL,
    clause_id         TEXT,
    deviation_rule_id TEXT,
    description       TEXT        NOT NULL,
    risk_level        TEXT        NOT NULL DEFAULT 'MEDIUM'
                      CHECK (risk_level IN ('LOW', 'MEDIUM', 'HIGH', 'CRITICAL')),
    status            TEXT        NOT NULL DEFAULT 'OPEN'
                      CHECK (status IN ('OPEN', 'CLEARED', 'REJECTED', 'WITHDRAWN')),
    raised_by         TEXT        NOT NULL,
    raised_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by        TEXT,
    decided_at        TIMESTAMPTZ,
    decision_note     TEXT,
    PRIMARY KEY (deviation_id, tenant_id),
    FOREIGN KEY (contract_id, tenant_id) REFERENCES contracts (contract_id, tenant_id)
);

ALTER TABLE contract_deviations ENABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS contract_deviations_tenant_isolation ON contract_deviations;
CREATE POLICY contract_deviations_tenant_isolation ON contract_deviations
    USING (tenant_id = current_setting('app.tenant_id', true));

CREATE INDEX IF NOT EXISTS idx_contract_deviations_contract
    ON contract_deviations (tenant_id, contract_id, status);

COMMIT;
