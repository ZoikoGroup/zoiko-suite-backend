-- LEG-07 completion: what the audit of the spec (§9) found missing.
--
--   obligation_evidence  append-only evidence of an obligation: the source clause span it came from, the check of the
--                        source contract, completion, breach, waiver, notices and dispute material. Evidence is cited,
--                        never inferred: a row holds a reference to the document, not a claim that it is genuine.
--   due sweep            ACTIVE obligations whose due date has arrived are announced DUE by the service itself. It
--                        finds them across tenants through a SELECT-only policy and closes each in its own tenant's
--                        transaction, like the contract expiry sweep. The basis is the date alone.
BEGIN;

CREATE TABLE IF NOT EXISTS obligation_evidence (
    evidence_id     TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    obligation_id   TEXT        NOT NULL,
    legal_entity_id TEXT        NOT NULL,
    kind            TEXT        NOT NULL,
    reference       TEXT        NOT NULL,
    description     TEXT        NOT NULL DEFAULT '',
    recorded_by     TEXT        NOT NULL,
    recorded_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (evidence_id, tenant_id),
    CONSTRAINT ck_obl_evidence_kind CHECK (kind IN
        ('SOURCE_SPAN','SOURCE_CONTRACT_CHECK','COMPLETION','BREACH','WAIVER','NOTICE','DISPUTE','OTHER')),
    CONSTRAINT ck_obl_evidence_ref CHECK (btrim(reference) <> '')
);
CREATE INDEX IF NOT EXISTS idx_obl_evidence ON obligation_evidence (tenant_id, obligation_id, recorded_at);

CREATE OR REPLACE FUNCTION obligation_evidence_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'obligation_evidence is append-only';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_obligation_evidence_guard ON obligation_evidence;
CREATE TRIGGER trg_obligation_evidence_guard BEFORE UPDATE OR DELETE ON obligation_evidence
    FOR EACH ROW EXECUTE FUNCTION obligation_evidence_guard();

ALTER TABLE obligation_evidence ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_evidence FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_evidence_tenant_isolation ON obligation_evidence;
CREATE POLICY obligation_evidence_tenant_isolation ON obligation_evidence FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- The due sweep finds ACTIVE obligations past their due date across tenants through this SELECT-only policy (it
-- names itself with app.obligation_due); each is then announced DUE in its own tenant's transaction.
DROP POLICY IF EXISTS obligations_due_scan ON obligations;
CREATE POLICY obligations_due_scan ON obligations FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.obligation_due', true), ''), 'false') = 'true');
CREATE INDEX IF NOT EXISTS idx_obligations_due_scan ON obligations (due_date) WHERE status = 'ACTIVE';

COMMIT;
