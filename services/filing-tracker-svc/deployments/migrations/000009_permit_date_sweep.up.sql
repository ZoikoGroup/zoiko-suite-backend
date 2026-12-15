-- LEG-10: the permit date sweep emits permit.renewal_due and permit.expired when the dates say so. It changes no
-- status: a date having passed is not the authority's word (spec 12.1), so the sweep only announces it, once per
-- expiry date, and RecordExpiry stays the one way a permit becomes EXPIRED.
--
-- It crosses tenants only to FIND permits that are due a notice, through these SELECT-only policies (the sweep names
-- itself with app.permit_sweep). Each notice is then written in a transaction scoped to that permit's tenant, so the
-- history row and the outbox event pass the tenant policies like any request's.
BEGIN;

DROP POLICY IF EXISTS permits_sweep_scan ON permits;
CREATE POLICY permits_sweep_scan ON permits FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.permit_sweep', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS permit_events_sweep_scan ON permit_events;
CREATE POLICY permit_events_sweep_scan ON permit_events FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.permit_sweep', true), ''), 'false') = 'true');

CREATE INDEX IF NOT EXISTS idx_permits_sweep ON permits (expires_on) WHERE status IN ('ACTIVE','SUSPENDED') AND expires_on IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_permit_events_notice ON permit_events (tenant_id, permit_id, event_type) WHERE event_type IN ('permit.renewal_due','permit.expired');

COMMIT;
