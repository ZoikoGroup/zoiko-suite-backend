-- 000029 (14 Dec 2026): links left ACTIVE on a revoked federation connection are suspended.
--
-- Revoking a connection now suspends its ACTIVE links in the same transaction
-- (store SetStatus). Links revoked before that stayed ACTIVE: a later connection
-- for the same issuer silently inherited them, and the console's "Federated SSO"
-- share counted them. This repairs those rows. An administrator re-points one
-- to a replacement connection with POST /v1/federation/links.
--
-- federation_links forces row security per tenant, so the tenants are found
-- through the provisioning worker's read policy and each is updated under its
-- own app.tenant_id, also for a migrating role without BYPASSRLS.

DO $$
DECLARE
    t TEXT;
BEGIN
    PERFORM set_config('app.federation_worker', 'on', true);
    FOR t IN SELECT DISTINCT tenant_id FROM federation_links WHERE status = 'ACTIVE' LOOP
        PERFORM set_config('app.tenant_id', t, true);
        UPDATE federation_links fl SET status = 'SUSPENDED'
          FROM federation_connections fc
         WHERE fl.tenant_id = t AND fl.status = 'ACTIVE'
           AND fc.connection_id = fl.connection_id AND fc.status = 'REVOKED';
    END LOOP;
END $$;
