BEGIN;
DROP INDEX IF EXISTS idx_ip_events_notice;
DROP INDEX IF EXISTS idx_ip_assets_sweep;
DROP POLICY IF EXISTS ip_events_sweep_scan ON ip_events;
DROP POLICY IF EXISTS ip_assets_sweep_scan ON ip_assets;
COMMIT;
