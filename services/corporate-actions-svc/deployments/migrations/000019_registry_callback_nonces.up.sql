-- Single-use nonces for signed registry callbacks (directive ZS-LEG-DEC-055 S2).
--
-- A signed callback names a nonce; the service records (tenant, key id, nonce) the first time it is seen and refuses
-- any later callback with the same triple until the row has expired (expires_at is first_seen + REGISTRY_CALLBACK_NONCE_TTL,
-- which is at least twice the accepted timestamp skew, so a nonce never expires while its timestamp is still acceptable).
-- The table IS tenant-scoped: the tenant is part of the signed string and must equal the verified tenant, so RLS applies
-- as for every other table here. It holds no payload and no secret: only identifiers and two timestamps, one write per callback.
-- Expired rows are pruned (bounded) by the next callback of the same tenant; a row is otherwise only inserted, or
-- re-claimed in place when it has expired.
BEGIN;

CREATE TABLE IF NOT EXISTS registry_callback_nonces (
    tenant_id     TEXT        NOT NULL,
    key_id        TEXT        NOT NULL,
    nonce         TEXT        NOT NULL,
    first_seen_at TIMESTAMPTZ NOT NULL,
    expires_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (tenant_id, key_id, nonce),
    CONSTRAINT ck_callback_nonce_fields CHECK (btrim(tenant_id) <> '' AND btrim(key_id) <> '' AND length(nonce) BETWEEN 16 AND 128),
    CONSTRAINT ck_callback_nonce_window CHECK (expires_at > first_seen_at)
);
CREATE INDEX IF NOT EXISTS idx_callback_nonces_expiry ON registry_callback_nonces (tenant_id, expires_at);

ALTER TABLE registry_callback_nonces ENABLE ROW LEVEL SECURITY;
ALTER TABLE registry_callback_nonces FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS registry_callback_nonces_tenant_isolation ON registry_callback_nonces;
CREATE POLICY registry_callback_nonces_tenant_isolation ON registry_callback_nonces FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

COMMIT;
