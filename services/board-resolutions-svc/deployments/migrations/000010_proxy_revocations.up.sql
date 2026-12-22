-- Proxy revocation (Round 2 directive Q6(b): revocation is mandatory before digital proxy voting is enabled).
--
-- A proxy delegation row is immutable once recorded, so a revocation is its own append-only fact: who revoked, why,
-- on what evidence, and from when. It is effective from revoked_at (the server's clock at the moment it is recorded)
-- and is PROSPECTIVE: a ballot already cast under the delegation is kept and counted as cast; the delegation simply
-- cannot be used for a vote cast at or after revoked_at. Nothing is deleted or rewritten. A delegation is revoked at
-- most once.
BEGIN;

CREATE TABLE IF NOT EXISTS board_resolution_proxy_revocations (
    revocation_id   UUID        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    delegation_id   UUID        NOT NULL,
    resolution_id   TEXT        NOT NULL,
    revoked_by      TEXT        NOT NULL,
    revoked_at      TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    reason          TEXT        NOT NULL,
    evidence_ref    TEXT,
    PRIMARY KEY (revocation_id, tenant_id),
    CONSTRAINT uq_proxy_revocation_once UNIQUE (tenant_id, delegation_id),
    CONSTRAINT ck_proxy_revocation_reason CHECK (btrim(reason) <> ''),
    CONSTRAINT fk_proxy_revocation_delegation FOREIGN KEY (delegation_id, tenant_id)
        REFERENCES board_resolution_proxy_delegations (delegation_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_proxy_revocations_res ON board_resolution_proxy_revocations (tenant_id, resolution_id);

-- board_resolution_append_only_guard() is created by migration 000006.
DROP TRIGGER IF EXISTS trg_board_resolution_proxy_revocations_guard ON board_resolution_proxy_revocations;
CREATE TRIGGER trg_board_resolution_proxy_revocations_guard BEFORE UPDATE OR DELETE ON board_resolution_proxy_revocations
    FOR EACH ROW EXECUTE FUNCTION board_resolution_append_only_guard();

ALTER TABLE board_resolution_proxy_revocations ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_resolution_proxy_revocations FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS board_resolution_proxy_revocations_tenant_isolation ON board_resolution_proxy_revocations;
CREATE POLICY board_resolution_proxy_revocations_tenant_isolation ON board_resolution_proxy_revocations FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
