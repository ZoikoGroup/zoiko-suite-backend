-- Optional optimistic concurrency. The two aggregates with state-transition commands (meetings, resolutions) carry a
-- row_version that starts at 1 and is incremented by a BEFORE UPDATE trigger on every update, so no write path can
-- forget it. It is deliberately distinct from board_resolutions.text_version (the resolution TEXT counter).
-- History/ledger tables (board_meeting_transitions, board_resolution_votes, text versions, ...) are not touched, and the
-- existing text-lock and append-only triggers stay as they are.
BEGIN;

ALTER TABLE board_meetings    ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE board_resolutions ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;

ALTER TABLE board_meetings    DROP CONSTRAINT IF EXISTS board_meetings_row_version_positive;
ALTER TABLE board_meetings    ADD CONSTRAINT board_meetings_row_version_positive CHECK (row_version >= 1);
ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_row_version_positive;
ALTER TABLE board_resolutions ADD CONSTRAINT board_resolutions_row_version_positive CHECK (row_version >= 1);

CREATE OR REPLACE FUNCTION board_bump_row_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_board_meetings_row_version ON board_meetings;
CREATE TRIGGER trg_board_meetings_row_version BEFORE UPDATE ON board_meetings
    FOR EACH ROW EXECUTE FUNCTION board_bump_row_version();
DROP TRIGGER IF EXISTS trg_board_resolutions_row_version ON board_resolutions;
CREATE TRIGGER trg_board_resolutions_row_version BEFORE UPDATE ON board_resolutions
    FOR EACH ROW EXECUTE FUNCTION board_bump_row_version();

COMMIT;
