BEGIN;
DROP TRIGGER IF EXISTS trg_board_resolutions_row_version ON board_resolutions;
DROP TRIGGER IF EXISTS trg_board_meetings_row_version ON board_meetings;
DROP FUNCTION IF EXISTS board_bump_row_version();
ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_row_version_positive;
ALTER TABLE board_meetings    DROP CONSTRAINT IF EXISTS board_meetings_row_version_positive;
ALTER TABLE board_resolutions DROP COLUMN IF EXISTS row_version;
ALTER TABLE board_meetings    DROP COLUMN IF EXISTS row_version;
COMMIT;
