BEGIN;
DROP TRIGGER IF EXISTS trg_board_resolutions_text_lock ON board_resolutions;
DROP FUNCTION IF EXISTS board_resolutions_text_lock();
DROP TABLE IF EXISTS board_resolution_conflicts, board_resolution_vote_invalidations, board_resolution_text_versions;
DROP FUNCTION IF EXISTS board_resolution_append_only_guard();
ALTER TABLE board_resolutions
    DROP COLUMN IF EXISTS mode, DROP COLUMN IF EXISTS content_digest, DROP COLUMN IF EXISTS text_version,
    DROP COLUMN IF EXISTS proposed_at, DROP COLUMN IF EXISTS roster_as_of, DROP COLUMN IF EXISTS roster_verification,
    DROP COLUMN IF EXISTS quorum_met_at, DROP COLUMN IF EXISTS minutes_vault_id, DROP COLUMN IF EXISTS minutes_digest,
    DROP COLUMN IF EXISTS minutes_approved_by, DROP COLUMN IF EXISTS minutes_approved_at, DROP COLUMN IF EXISTS executed_by,
    DROP COLUMN IF EXISTS executed_at, DROP COLUMN IF EXISTS execution_vault_id, DROP COLUMN IF EXISTS execution_reference,
    DROP COLUMN IF EXISTS archived_by, DROP COLUMN IF EXISTS archived_at, DROP COLUMN IF EXISTS archive_reason;
ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_mode_known;
ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_status_known;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_status_known
    CHECK (status IN ('PROPOSED','OPEN','PASSED','FAILED','SUPERSEDED')) NOT VALID;
ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_open_has_quorum;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_open_has_quorum CHECK (status = 'PROPOSED' OR quorum_threshold IS NOT NULL) NOT VALID;
COMMIT;
