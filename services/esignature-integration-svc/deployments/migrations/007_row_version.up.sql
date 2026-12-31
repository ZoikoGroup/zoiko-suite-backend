-- Optional optimistic concurrency for the envelope and participant aggregates.
-- row_version starts at 1 and is incremented by a BEFORE UPDATE trigger on every
-- update, so it cannot be forgotten or forged by a writer. Callers that send
-- expected_version / X-Expected-Version get a 409 version_conflict when it no
-- longer matches. Existing state-machine triggers are untouched.
BEGIN;

CREATE OR REPLACE FUNCTION bump_row_version() RETURNS TRIGGER AS $$
BEGIN
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE participants ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;

DROP TRIGGER IF EXISTS trg_signature_envelopes_row_version ON signature_envelopes;
CREATE TRIGGER trg_signature_envelopes_row_version
    BEFORE UPDATE ON signature_envelopes
    FOR EACH ROW EXECUTE FUNCTION bump_row_version();

DROP TRIGGER IF EXISTS trg_participants_row_version ON participants;
CREATE TRIGGER trg_participants_row_version
    BEFORE UPDATE ON participants
    FOR EACH ROW EXECUTE FUNCTION bump_row_version();

COMMIT;
