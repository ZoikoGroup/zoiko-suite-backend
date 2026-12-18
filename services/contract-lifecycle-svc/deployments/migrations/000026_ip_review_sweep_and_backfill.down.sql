-- Destroys the backfill marks. Territory rows the backfill derived stay (origin is dropped with the column), so the
-- register keeps every territory it was given.
BEGIN;
DROP TABLE IF EXISTS ip_backfill_marks;
DROP FUNCTION IF EXISTS ip_backfill_marks_guard();
DROP TRIGGER IF EXISTS trg_ip_territory_origin_guard ON ip_asset_territories;
DROP FUNCTION IF EXISTS ip_territory_origin_guard();
ALTER TABLE ip_asset_territories DROP CONSTRAINT IF EXISTS ck_ip_territory_origin;
ALTER TABLE ip_asset_territories DROP COLUMN IF EXISTS origin;
DROP INDEX IF EXISTS idx_ip_encumbrances_active;
DROP INDEX IF EXISTS idx_ip_events_review;
DROP POLICY IF EXISTS ip_licences_sweep_scan ON ip_licences;
DROP POLICY IF EXISTS ip_encumbrances_sweep_scan ON ip_encumbrances;
DROP POLICY IF EXISTS ip_asset_territories_sweep_scan ON ip_asset_territories;
COMMIT;
