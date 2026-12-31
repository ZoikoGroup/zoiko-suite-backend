BEGIN;
DROP INDEX IF EXISTS idx_permit_events_notice;
DROP INDEX IF EXISTS idx_permits_sweep;
DROP POLICY IF EXISTS permit_events_sweep_scan ON permit_events;
DROP POLICY IF EXISTS permits_sweep_scan ON permits;
COMMIT;
