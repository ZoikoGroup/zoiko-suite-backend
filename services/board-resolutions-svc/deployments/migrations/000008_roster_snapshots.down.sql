BEGIN;
ALTER TABLE board_resolutions DROP COLUMN IF EXISTS roster_snapshot_id;
DROP TABLE IF EXISTS board_resolution_roster_snapshots;
COMMIT;
