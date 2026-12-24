-- Cap-table certification (directive ZS-LEG-DEC-055 item L20, design LEGAL_L20_CAP_TABLE_CERTIFICATION_DESIGN.md, phase 1).
--
-- ownership_snapshots (000004) stays untouched and immutable. OWNERSHIP_SNAPSHOT_CERTIFY remains the MAKER step ("I froze
-- and reconciled this cap table"). This migration adds the CHECKER step and a stored, guarded status:
--   cap_table_certifications          one row per certification attempt of one snapshot; the lifecycle moves under a guard
--                                     trigger (same pattern as legal_containment_switches, 000017)
--   cap_table_certification_history   append-only audit, one row per transition, written in the transition's transaction
--   cap_table_certification_evidence  append-only references to register_evidence rows; the document_check is COPIED from the
--                                     evidence row (VERIFIED or NOT_CHECKED) and never upgraded here
-- plus the OWNERSHIP_SNAPSHOT_CERTIFICATION containment class (modelled on board-resolutions 000012).
--
-- What a certification covers, and what it does NOT: it covers ledger consistency (cap table as of the date equals the hash,
-- issued capital equals the sum of holder positions, the ledger fingerprint at the time, a second person reviewed the cited
-- evidence references). It does NOT certify holder identity (UNVERIFIED), registry acceptance (NOT_CONNECTED), the legal
-- validity of any issuance or the completeness of evidence.
--
-- Nothing here makes any command succeed that would otherwise be refused. The gate that consumes a certification is behind
-- REQUIRE_CERTIFIED_CAP_TABLE (default false = shadow); the migration alone changes no behaviour of an existing flow.
BEGIN;

CREATE TABLE IF NOT EXISTS cap_table_certifications (
    certification_id      TEXT        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    legal_entity_id       TEXT        NOT NULL,
    as_of                 DATE        NOT NULL,
    snapshot_id           TEXT        NOT NULL,
    snapshot_content_hash TEXT        NOT NULL,
    -- who froze the snapshot (OWNERSHIP_SNAPSHOT_CERTIFY): the checker must differ from them as well as from the maker
    snapshot_certified_by TEXT        NOT NULL,
    -- sha256 over the counted ledger (txn id, normalised status, reversal link) up to as_of plus the entity's class set
    ledger_fingerprint    TEXT        NOT NULL,
    status                TEXT        NOT NULL DEFAULT 'PROPOSED',
    scope_statement       TEXT        NOT NULL,
    submitted_by          TEXT        NOT NULL,
    submitted_at          TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    decided_by            TEXT,
    decided_at            TIMESTAMPTZ,
    decision_reason       TEXT,
    invalidated_at        TIMESTAMPTZ,
    invalidated_by_txn_id TEXT,
    invalidation_reason   TEXT,
    revoked_by            TEXT,
    revoked_at            TIMESTAMPTZ,
    revoke_reason         TEXT,
    superseded_at         TIMESTAMPTZ,
    row_version           BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (certification_id, tenant_id),
    CONSTRAINT fk_cap_cert_snapshot FOREIGN KEY (snapshot_id, tenant_id) REFERENCES ownership_snapshots (snapshot_id, tenant_id),
    CONSTRAINT ck_cap_cert_status CHECK (status IN ('PROPOSED','CERTIFIED','REJECTED','INVALIDATED','REVOKED','SUPERSEDED')),
    CONSTRAINT ck_cap_cert_scope CHECK (btrim(legal_entity_id) <> '' AND btrim(snapshot_id) <> '' AND btrim(ledger_fingerprint) <> ''),
    CONSTRAINT ck_cap_cert_submitter CHECK (btrim(submitted_by) <> '' AND btrim(snapshot_certified_by) <> ''),
    -- maker-checker: the checker is a different principal from the maker AND from the snapshot's certifier (normalised)
    CONSTRAINT ck_cap_cert_checker CHECK (decided_by IS NULL OR (
        btrim(decided_by) <> ''
        AND lower(btrim(decided_by)) <> lower(btrim(submitted_by))
        AND lower(btrim(decided_by)) <> lower(btrim(snapshot_certified_by)))),
    CONSTRAINT ck_cap_cert_decided_pair CHECK ((decided_by IS NULL) = (decided_at IS NULL)),
    CONSTRAINT ck_cap_cert_decided_present CHECK (status NOT IN ('CERTIFIED','REJECTED') OR (decided_by IS NOT NULL AND decided_at IS NOT NULL)),
    CONSTRAINT ck_cap_cert_invalidated CHECK (status <> 'INVALIDATED' OR (invalidated_at IS NOT NULL AND btrim(coalesce(invalidation_reason,'')) <> '')),
    CONSTRAINT ck_cap_cert_revoked CHECK (status <> 'REVOKED' OR (revoked_by IS NOT NULL AND revoked_at IS NOT NULL AND btrim(coalesce(revoke_reason,'')) <> ''))
);

-- At most one open (PROPOSED or CERTIFIED) certification per entity and date: concurrent submissions cannot both succeed.
CREATE UNIQUE INDEX IF NOT EXISTS uq_cap_cert_open ON cap_table_certifications (tenant_id, legal_entity_id, as_of)
    WHERE status IN ('PROPOSED','CERTIFIED');
CREATE INDEX IF NOT EXISTS idx_cap_cert_entity ON cap_table_certifications (tenant_id, legal_entity_id, as_of DESC, submitted_at DESC);

CREATE TABLE IF NOT EXISTS cap_table_certification_history (
    audit_id         BIGSERIAL   PRIMARY KEY,
    certification_id TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    action           TEXT        NOT NULL,
    actor_id         TEXT        NOT NULL,
    from_status      TEXT        NOT NULL DEFAULT '',
    to_status        TEXT        NOT NULL,
    row_version      BIGINT      NOT NULL,
    correlation_id   TEXT        NOT NULL DEFAULT '',
    detail           JSONB       NOT NULL DEFAULT '{}'::jsonb,
    at               TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT ck_cap_cert_history_actor CHECK (btrim(actor_id) <> ''),
    CONSTRAINT ck_cap_cert_history_action CHECK (action IN ('SUBMIT','APPROVE','REJECT','INVALIDATE','REVOKE','SUPERSEDE')),
    CONSTRAINT fk_cap_cert_history FOREIGN KEY (certification_id, tenant_id) REFERENCES cap_table_certifications (certification_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_cap_cert_history ON cap_table_certification_history (tenant_id, certification_id, audit_id);

CREATE TABLE IF NOT EXISTS cap_table_certification_evidence (
    certification_id TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    evidence_id      TEXT        NOT NULL,
    -- copied from register_evidence at the time of citing; VERIFIED only if the vault verified it when it was attached
    document_check   TEXT        NOT NULL,
    attached_by      TEXT        NOT NULL,
    attached_at      TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (certification_id, evidence_id, tenant_id),
    CONSTRAINT ck_cap_cert_evidence_check CHECK (document_check IN ('VERIFIED','NOT_CHECKED')),
    CONSTRAINT fk_cap_cert_evidence_cert FOREIGN KEY (certification_id, tenant_id) REFERENCES cap_table_certifications (certification_id, tenant_id),
    CONSTRAINT fk_cap_cert_evidence_ev FOREIGN KEY (evidence_id, tenant_id) REFERENCES register_evidence (evidence_id, tenant_id)
);

-- Transition guard. Identity columns never change; the status machine only moves forward; set-once columns are written
-- once; the version moves by exactly one. Terminal states (REJECTED, INVALIDATED, REVOKED, SUPERSEDED) never move.
CREATE OR REPLACE FUNCTION cap_table_certification_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'cap table certifications are never deleted' USING ERRCODE = '23000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PROPOSED' OR NEW.decided_by IS NOT NULL OR NEW.row_version <> 1
           OR NEW.invalidated_at IS NOT NULL OR NEW.revoked_at IS NOT NULL THEN
            RAISE EXCEPTION 'a cap table certification starts PROPOSED, undecided, at version 1' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.certification_id <> OLD.certification_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.legal_entity_id <> OLD.legal_entity_id
       OR NEW.as_of <> OLD.as_of OR NEW.snapshot_id <> OLD.snapshot_id OR NEW.snapshot_content_hash <> OLD.snapshot_content_hash
       OR NEW.snapshot_certified_by <> OLD.snapshot_certified_by OR NEW.ledger_fingerprint <> OLD.ledger_fingerprint
       OR NEW.scope_statement <> OLD.scope_statement OR NEW.submitted_by <> OLD.submitted_by OR NEW.submitted_at <> OLD.submitted_at THEN
        RAISE EXCEPTION 'cap table certification identity, snapshot, fingerprint, scope and maker are immutable' USING ERRCODE = '23514';
    END IF;
    IF NOT ((OLD.status = 'PROPOSED'  AND NEW.status IN ('CERTIFIED','REJECTED','SUPERSEDED'))
         OR (OLD.status = 'CERTIFIED' AND NEW.status IN ('INVALIDATED','REVOKED','SUPERSEDED'))) THEN
        RAISE EXCEPTION 'cap table certification cannot move from % to %', OLD.status, NEW.status USING ERRCODE = '23514';
    END IF;
    IF OLD.decided_by IS NOT NULL AND (NEW.decided_by IS DISTINCT FROM OLD.decided_by OR NEW.decided_at IS DISTINCT FROM OLD.decided_at
                                       OR NEW.decision_reason IS DISTINCT FROM OLD.decision_reason) THEN
        RAISE EXCEPTION 'the decision on a cap table certification is immutable' USING ERRCODE = '23514';
    END IF;
    IF (OLD.invalidated_at IS NOT NULL AND (NEW.invalidated_at IS DISTINCT FROM OLD.invalidated_at OR NEW.invalidated_by_txn_id IS DISTINCT FROM OLD.invalidated_by_txn_id
                                            OR NEW.invalidation_reason IS DISTINCT FROM OLD.invalidation_reason))
       OR (OLD.revoked_at IS NOT NULL AND (NEW.revoked_at IS DISTINCT FROM OLD.revoked_at OR NEW.revoked_by IS DISTINCT FROM OLD.revoked_by
                                           OR NEW.revoke_reason IS DISTINCT FROM OLD.revoke_reason)) THEN
        RAISE EXCEPTION 'invalidation and revocation details are set once' USING ERRCODE = '23514';
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_cap_table_certification_guard ON cap_table_certifications;
CREATE TRIGGER trg_cap_table_certification_guard BEFORE INSERT OR UPDATE OR DELETE ON cap_table_certifications
    FOR EACH ROW EXECUTE FUNCTION cap_table_certification_guard();

CREATE OR REPLACE FUNCTION cap_table_certification_append_only() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME USING ERRCODE = '23000';
END
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_cap_table_certification_history_guard ON cap_table_certification_history;
CREATE TRIGGER trg_cap_table_certification_history_guard BEFORE UPDATE OR DELETE ON cap_table_certification_history
    FOR EACH ROW EXECUTE FUNCTION cap_table_certification_append_only();
DROP TRIGGER IF EXISTS trg_cap_table_certification_evidence_guard ON cap_table_certification_evidence;
CREATE TRIGGER trg_cap_table_certification_evidence_guard BEFORE UPDATE OR DELETE ON cap_table_certification_evidence
    FOR EACH ROW EXECUTE FUNCTION cap_table_certification_append_only();

ALTER TABLE cap_table_certifications ENABLE ROW LEVEL SECURITY;
ALTER TABLE cap_table_certifications FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cap_table_certifications_tenant_isolation ON cap_table_certifications;
CREATE POLICY cap_table_certifications_tenant_isolation ON cap_table_certifications FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
ALTER TABLE cap_table_certification_history ENABLE ROW LEVEL SECURITY;
ALTER TABLE cap_table_certification_history FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cap_table_certification_history_tenant_isolation ON cap_table_certification_history;
CREATE POLICY cap_table_certification_history_tenant_isolation ON cap_table_certification_history FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
ALTER TABLE cap_table_certification_evidence ENABLE ROW LEVEL SECURITY;
ALTER TABLE cap_table_certification_evidence FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS cap_table_certification_evidence_tenant_isolation ON cap_table_certification_evidence;
CREATE POLICY cap_table_certification_evidence_tenant_isolation ON cap_table_certification_evidence FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- L20: certifying a cap table becomes a stoppable command class. The switch blocks NEW certifications only (submit, approve,
-- reject); reads, snapshots, revoke, the registry callback and the share-transaction lifecycle stay open.
ALTER TABLE legal_containment_switches DROP CONSTRAINT IF EXISTS ck_containment_class;
ALTER TABLE legal_containment_switches ADD CONSTRAINT ck_containment_class
    CHECK (command_class IN ('SHARE_FILING_CERTIFICATION','OWNERSHIP_SNAPSHOT_CERTIFICATION'));

COMMIT;
