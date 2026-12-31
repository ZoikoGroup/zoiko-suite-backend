BEGIN;
DROP TABLE IF EXISTS board_meeting_transitions;
DROP FUNCTION IF EXISTS board_meeting_transitions_guard();
-- A meeting already COMPLETED would violate the narrower set, so the constraint is restored NOT VALID.
ALTER TABLE board_meetings DROP CONSTRAINT IF EXISTS board_meetings_status_known;
ALTER TABLE board_meetings
    ADD CONSTRAINT board_meetings_status_known
    CHECK (status IN ('SCHEDULED', 'IN_PROGRESS', 'ADJOURNED', 'CANCELLED')) NOT VALID;
COMMIT;
