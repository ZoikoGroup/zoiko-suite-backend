-- LEG-04 spec audit (section 6): the lifecycle stopped at Passed/Failed/Superseded. This migration adds the rest of
-- Draft -> Proposed -> Open -> Passed/Failed -> Executed -> Effective -> Superseded/Archived, the text-digest freeze
-- (a changed text invalidates votes), conflict declarations, minutes approval, execution evidence, and written-consent
-- resolutions. Everything is additive; existing rows keep their meaning.
--
-- Effective is not stored: it is derived on read from the executed status and the effective dates, the same way
-- standing is derived elsewhere in this platform.
BEGIN;

ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_status_known;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_status_known
    CHECK (status IN ('DRAFT','PROPOSED','OPEN','PASSED','FAILED','EXECUTED','SUPERSEDED','ARCHIVED')) NOT VALID;

ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_open_has_quorum;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_open_has_quorum
    CHECK (status IN ('DRAFT','PROPOSED') OR quorum_threshold IS NOT NULL) NOT VALID;

ALTER TABLE board_resolutions
    ADD COLUMN IF NOT EXISTS mode                TEXT NOT NULL DEFAULT 'MEETING',
    ADD COLUMN IF NOT EXISTS content_digest      TEXT,
    ADD COLUMN IF NOT EXISTS text_version        INTEGER NOT NULL DEFAULT 1,
    ADD COLUMN IF NOT EXISTS proposed_at         TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS roster_as_of        DATE,
    ADD COLUMN IF NOT EXISTS roster_verification TEXT,
    ADD COLUMN IF NOT EXISTS quorum_met_at       TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS minutes_vault_id    TEXT,
    ADD COLUMN IF NOT EXISTS minutes_digest      TEXT,
    ADD COLUMN IF NOT EXISTS minutes_approved_by TEXT,
    ADD COLUMN IF NOT EXISTS minutes_approved_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS executed_by         TEXT,
    ADD COLUMN IF NOT EXISTS executed_at         TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS execution_vault_id  TEXT,
    ADD COLUMN IF NOT EXISTS execution_reference TEXT,
    ADD COLUMN IF NOT EXISTS archived_by         TEXT,
    ADD COLUMN IF NOT EXISTS archived_at         TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS archive_reason      TEXT;

ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_mode_known;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_mode_known CHECK (mode IN ('MEETING','WRITTEN_CONSENT'));

-- Existing rows get the digest of the text they hold today, so the freeze check has a baseline.
UPDATE board_resolutions
   SET content_digest = encode(sha256(convert_to(content, 'UTF8')), 'hex')
 WHERE content_digest IS NULL;

-- Append-only history of every version of the resolution text.
CREATE TABLE IF NOT EXISTS board_resolution_text_versions (
    resolution_id     TEXT        NOT NULL,
    tenant_id         TEXT        NOT NULL,
    version           INTEGER     NOT NULL,
    content           TEXT        NOT NULL,
    content_digest    TEXT        NOT NULL,
    changed_by        TEXT        NOT NULL,
    changed_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    reason            TEXT,
    votes_invalidated INTEGER     NOT NULL DEFAULT 0,
    PRIMARY KEY (resolution_id, tenant_id, version)
);
INSERT INTO board_resolution_text_versions (resolution_id, tenant_id, version, content, content_digest, changed_by, changed_at, reason)
SELECT resolution_id, tenant_id, 1, content, content_digest, created_by, created_at, 'initial text'
  FROM board_resolutions
ON CONFLICT DO NOTHING;

-- A vote voided because the text changed after voting began. The vote is evidence, so it is copied here rather than
-- dropped without trace.
CREATE TABLE IF NOT EXISTS board_resolution_vote_invalidations (
    resolution_id      TEXT        NOT NULL,
    tenant_id          TEXT        NOT NULL,
    voter_principal_id TEXT        NOT NULL,
    vote               TEXT        NOT NULL,
    cast_at            TIMESTAMPTZ NOT NULL,
    cast_by            TEXT        NOT NULL,
    text_version       INTEGER     NOT NULL,
    invalidated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    invalidated_by     TEXT        NOT NULL,
    reason             TEXT
);
CREATE INDEX IF NOT EXISTS idx_vote_invalidations_res ON board_resolution_vote_invalidations (tenant_id, resolution_id);

-- Conflicts of interest declared by a roster member. Recorded, never edited. Whether a declared conflict bars the
-- vote is a jurisdiction/entity rule this service does not hold, so it is not enforced here.
CREATE TABLE IF NOT EXISTS board_resolution_conflicts (
    conflict_id        TEXT        NOT NULL,
    resolution_id      TEXT        NOT NULL,
    tenant_id          TEXT        NOT NULL,
    voter_principal_id TEXT        NOT NULL,
    nature             TEXT        NOT NULL,
    declared_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    declared_by        TEXT        NOT NULL,
    PRIMARY KEY (conflict_id, tenant_id),
    CONSTRAINT ck_conflict_nature CHECK (btrim(nature) <> '')
);
CREATE INDEX IF NOT EXISTS idx_conflicts_res ON board_resolution_conflicts (tenant_id, resolution_id);

CREATE OR REPLACE FUNCTION board_resolution_append_only_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['board_resolution_text_versions','board_resolution_vote_invalidations','board_resolution_conflicts'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%s_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%s_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION board_resolution_append_only_guard()', t, t);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format($p$CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true))$p$, t || '_tenant_isolation', t);
    END LOOP;
END $$;

-- The text is locked once voting has closed: a passed resolution's text is what was voted on. Defence in depth under
-- the API, which has no such route.
CREATE OR REPLACE FUNCTION board_resolutions_text_lock() RETURNS trigger AS $$
BEGIN
    IF OLD.status NOT IN ('DRAFT','PROPOSED','OPEN') AND NEW.content IS DISTINCT FROM OLD.content THEN
        RAISE EXCEPTION 'resolution text is locked once voting has closed';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_board_resolutions_text_lock ON board_resolutions;
CREATE TRIGGER trg_board_resolutions_text_lock BEFORE UPDATE ON board_resolutions
    FOR EACH ROW EXECUTE FUNCTION board_resolutions_text_lock();

COMMIT;
