-- LEG-04: a meeting could be created and then never move: every meeting stayed SCHEDULED because the service had no
-- command that changed its status. This adds COMPLETED to the status set and an append-only history of every
-- transition (who, when, from, to, and why), so what happened to a meeting is recoverable and a cancellation always
-- carries its reason.
--
-- The CHECK is replaced NOT VALID, as 000002 did: it constrains every write from now on without rejecting history.
BEGIN;

ALTER TABLE board_meetings DROP CONSTRAINT IF EXISTS board_meetings_status_known;
ALTER TABLE board_meetings
    ADD CONSTRAINT board_meetings_status_known
    CHECK (status IN ('SCHEDULED', 'IN_PROGRESS', 'ADJOURNED', 'CANCELLED', 'COMPLETED')) NOT VALID;

CREATE TABLE IF NOT EXISTS board_meeting_transitions (
    transition_id TEXT        NOT NULL,
    tenant_id     TEXT        NOT NULL,
    meeting_id    TEXT        NOT NULL,
    from_status   TEXT        NOT NULL,
    to_status     TEXT        NOT NULL,
    action        TEXT        NOT NULL,
    reason        TEXT,
    actor_id      TEXT        NOT NULL,
    occurred_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (transition_id, tenant_id),
    CONSTRAINT ck_meeting_transition_action CHECK (action IN ('START','ADJOURN','RESUME','CANCEL','COMPLETE')),
    CONSTRAINT ck_meeting_transition_cancel_reason CHECK (action <> 'CANCEL' OR btrim(COALESCE(reason, '')) <> '')
);
CREATE INDEX IF NOT EXISTS idx_meeting_transitions_meeting ON board_meeting_transitions (tenant_id, meeting_id, occurred_at, transition_id);

CREATE OR REPLACE FUNCTION board_meeting_transitions_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'board_meeting_transitions is append-only';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_board_meeting_transitions_guard ON board_meeting_transitions;
CREATE TRIGGER trg_board_meeting_transitions_guard BEFORE UPDATE OR DELETE ON board_meeting_transitions
    FOR EACH ROW EXECUTE FUNCTION board_meeting_transitions_guard();

ALTER TABLE board_meeting_transitions ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_meeting_transitions FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS board_meeting_transitions_tenant_isolation ON board_meeting_transitions;
CREATE POLICY board_meeting_transitions_tenant_isolation ON board_meeting_transitions FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
