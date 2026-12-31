-- Voter roster sourced from the registers (LEG-04 section 6.1, gap "resolution voter roster sourced from registers").
-- Until now the roster frozen at OpenVoting was asserted by the caller and stored UNVERIFIED. This migration adds an
-- append-only ledger of roster snapshots: each row is one attempt to read the entity's directors (LEG-02) and voting
-- holders (LEG-03) from corporate-actions-svc, with its provenance. Everything is additive; a resolution opened with a
-- caller-asserted roster keeps roster_verification UNVERIFIED exactly as before.
--
--   status REGISTER    the register answered; entries, source_hash (sha256 of the raw responses), roster_hash (sha256
--                      of the sorted entries) and fetched_at say exactly what was read and when.
--   status NOT_CHECKED the register could not be read (unreachable, refused, malformed). No entries; failure_reason
--                      says why. Recorded so the attempt is auditable, and never usable to open voting.
--
-- A register person_id is used as the voter id. No person -> principal mapping exists in the platform, so
-- identity_mapping is UNVERIFIED on every snapshot rather than claiming the register proves who the principal is.
BEGIN;

CREATE TABLE IF NOT EXISTS board_resolution_roster_snapshots (
    snapshot_id      UUID        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    resolution_id    TEXT        NOT NULL,
    legal_entity_id  TEXT        NOT NULL,
    status           TEXT        NOT NULL,
    source           TEXT        NOT NULL DEFAULT 'REGISTER',
    include_sources  TEXT[]      NOT NULL,
    as_of            DATE        NOT NULL,
    fetched_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    fetched_by       TEXT        NOT NULL,
    source_version   TEXT,
    source_hash      TEXT,
    roster_hash      TEXT,
    identity_mapping TEXT        NOT NULL DEFAULT 'UNVERIFIED',
    failure_reason   TEXT,
    entries          JSONB       NOT NULL DEFAULT '[]'::jsonb,
    PRIMARY KEY (snapshot_id, tenant_id),
    CONSTRAINT ck_roster_snapshot_status CHECK (status IN ('REGISTER','NOT_CHECKED')),
    CONSTRAINT ck_roster_snapshot_source CHECK (source = 'REGISTER'),
    CONSTRAINT ck_roster_snapshot_register_has_hashes
        CHECK (status <> 'REGISTER' OR (source_hash IS NOT NULL AND roster_hash IS NOT NULL)),
    CONSTRAINT ck_roster_snapshot_not_checked_has_reason
        CHECK (status <> 'NOT_CHECKED' OR (failure_reason IS NOT NULL AND jsonb_array_length(entries) = 0))
);
CREATE INDEX IF NOT EXISTS idx_roster_snapshots_res ON board_resolution_roster_snapshots (tenant_id, resolution_id, fetched_at);

-- board_resolution_append_only_guard() is created by migration 000006.
DROP TRIGGER IF EXISTS trg_board_resolution_roster_snapshots_guard ON board_resolution_roster_snapshots;
CREATE TRIGGER trg_board_resolution_roster_snapshots_guard BEFORE UPDATE OR DELETE ON board_resolution_roster_snapshots
    FOR EACH ROW EXECUTE FUNCTION board_resolution_append_only_guard();

ALTER TABLE board_resolution_roster_snapshots ENABLE ROW LEVEL SECURITY;
ALTER TABLE board_resolution_roster_snapshots FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS roster_snapshots_tenant_isolation ON board_resolution_roster_snapshots;
CREATE POLICY roster_snapshots_tenant_isolation ON board_resolution_roster_snapshots FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- Which snapshot a resolution's frozen roster came from (NULL for a caller-asserted roster).
ALTER TABLE board_resolutions ADD COLUMN IF NOT EXISTS roster_snapshot_id UUID;

COMMIT;
