-- The expiry sweep closes EFFECTIVE contracts whose end date has passed and that
-- do not auto-renew. It crosses tenants only to FIND due rows, through this
-- SELECT-only policy (the sweep names itself with app.contract_expiry); each
-- contract is then closed in a transaction scoped to its own tenant, so the
-- write and the event it enqueues pass the tenant policies like any request's.
-- The disjunct admits SELECT only: it cannot write any tenant's rows.
BEGIN;

DROP POLICY IF EXISTS contracts_expiry_scan ON contracts;
CREATE POLICY contracts_expiry_scan ON contracts FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.contract_expiry', true), ''), 'false') = 'true');

-- The sweep's claim query: effective, non-renewing contracts with an end date.
CREATE INDEX IF NOT EXISTS idx_contracts_expiry_due
    ON contracts (effective_to)
    WHERE status = 'EFFECTIVE' AND auto_renew = false AND effective_to IS NOT NULL;

COMMIT;
