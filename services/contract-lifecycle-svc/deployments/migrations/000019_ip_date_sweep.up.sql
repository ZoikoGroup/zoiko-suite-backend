-- LEG-11: the IP date sweep emits ip.renewal_due and ip.expired when the dates say so. It changes no status: a date
-- having passed is not the office's word (spec 12.1), so the sweep only announces it, once per expiry date, and
-- RecordIPExpiry stays the one way an asset becomes EXPIRED.
--
-- It crosses tenants only to FIND assets due a notice, through these SELECT-only policies (the sweep names itself
-- with app.ip_sweep). Each notice is written in a transaction scoped to that asset's tenant.
BEGIN;

DROP POLICY IF EXISTS ip_assets_sweep_scan ON ip_assets;
CREATE POLICY ip_assets_sweep_scan ON ip_assets FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.ip_sweep', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS ip_events_sweep_scan ON ip_events;
CREATE POLICY ip_events_sweep_scan ON ip_events FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.ip_sweep', true), ''), 'false') = 'true');

CREATE INDEX IF NOT EXISTS idx_ip_assets_sweep ON ip_assets (expires_on) WHERE status = 'REGISTERED' AND expires_on IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ip_events_notice ON ip_events (tenant_id, asset_id, event_type) WHERE event_type IN ('ip.renewal_due','ip.expired');

COMMIT;
