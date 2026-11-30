-- 000018: obligation title, description and owner; links to the controls that
-- discharge an obligation (Obligations console, 30 Nov 2026).
--
-- title / description / owner_principal_id are attributes of the obligation
-- this service owns (Doc 03 s8.5). They are nullable: obligations recorded
-- before this migration keep reading exactly as they did, and an edit is a
-- PATCH with If-Match that emits obligation.updated naming them in
-- changed_fields.
--
-- obligation_control_links records which policy-svc control (by control_ref)
-- evidences an obligation. The control itself stays policy-svc's object; this
-- table holds only the link, which the obligation owns. A link is never
-- deleted and never edited: it is ended (ended_at / ended_by / end_reason set
-- once), and a new link to the same control may then be made. History stays
-- queryable (Doc 04 s2: no silent overwrite, no soft-delete).

BEGIN;

ALTER TABLE obligations ADD COLUMN IF NOT EXISTS title              VARCHAR(200);
ALTER TABLE obligations ADD COLUMN IF NOT EXISTS description        TEXT;
ALTER TABLE obligations ADD COLUMN IF NOT EXISTS owner_principal_id TEXT;

ALTER TABLE obligations DROP CONSTRAINT IF EXISTS obligations_title_not_blank;
ALTER TABLE obligations ADD CONSTRAINT obligations_title_not_blank
    CHECK (title IS NULL OR btrim(title) <> '');
ALTER TABLE obligations DROP CONSTRAINT IF EXISTS obligations_owner_not_blank;
ALTER TABLE obligations ADD CONSTRAINT obligations_owner_not_blank
    CHECK (owner_principal_id IS NULL OR btrim(owner_principal_id) <> '');

CREATE INDEX IF NOT EXISTS obligations_owner_idx
    ON obligations (tenant_id, owner_principal_id) WHERE owner_principal_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS obligation_control_links (
    link_id        uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id      uuid         NOT NULL,
    obligation_id  uuid         NOT NULL REFERENCES obligations (obligation_id),
    control_ref    VARCHAR(128) NOT NULL CHECK (btrim(control_ref) <> ''),
    control_title  TEXT,
    linked_by      TEXT         NOT NULL CHECK (btrim(linked_by) <> ''),
    linked_at      TIMESTAMPTZ  NOT NULL DEFAULT now(),
    correlation_id TEXT,
    ended_at       TIMESTAMPTZ,
    ended_by       TEXT,
    end_reason     TEXT,
    CONSTRAINT obligation_control_links_end_complete CHECK (
        (ended_at IS NULL AND ended_by IS NULL AND end_reason IS NULL)
        OR (ended_at IS NOT NULL AND ended_by IS NOT NULL AND btrim(ended_by) <> ''
            AND end_reason IS NOT NULL AND btrim(end_reason) <> '')
    )
);

-- One live link per control per obligation; ended links are history.
CREATE UNIQUE INDEX IF NOT EXISTS obligation_control_links_live_uq
    ON obligation_control_links (tenant_id, obligation_id, control_ref) WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS obligation_control_links_obligation_idx
    ON obligation_control_links (tenant_id, obligation_id, linked_at);

-- A link is ended once and is otherwise immutable.
CREATE OR REPLACE FUNCTION obligation_control_links_end_once() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.ended_at IS NOT NULL THEN
        RAISE EXCEPTION 'obligation_control_links: an ended link is immutable; link the control again instead'
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.link_id IS DISTINCT FROM OLD.link_id
       OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.obligation_id IS DISTINCT FROM OLD.obligation_id
       OR NEW.control_ref IS DISTINCT FROM OLD.control_ref
       OR NEW.control_title IS DISTINCT FROM OLD.control_title
       OR NEW.linked_by IS DISTINCT FROM OLD.linked_by
       OR NEW.linked_at IS DISTINCT FROM OLD.linked_at
       OR NEW.correlation_id IS DISTINCT FROM OLD.correlation_id THEN
        RAISE EXCEPTION 'obligation_control_links: only ended_at, ended_by and end_reason may be set, once'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS obligation_control_links_end_once ON obligation_control_links;
CREATE TRIGGER obligation_control_links_end_once BEFORE UPDATE ON obligation_control_links
    FOR EACH ROW EXECUTE FUNCTION obligation_control_links_end_once();

-- obligations_refuse_delete() is 000016's shared "rows are never deleted" guard.
DROP TRIGGER IF EXISTS obligation_control_links_no_delete ON obligation_control_links;
CREATE TRIGGER obligation_control_links_no_delete BEFORE DELETE ON obligation_control_links
    FOR EACH ROW EXECUTE FUNCTION obligations_refuse_delete();

ALTER TABLE obligation_control_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_control_links FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_control_links_tenant_isolation ON obligation_control_links;
CREATE POLICY obligation_control_links_tenant_isolation ON obligation_control_links FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

COMMENT ON TABLE obligation_control_links IS
    'Which policy-svc control evidences an obligation (000018). Ended, never deleted.';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_obligations') THEN
        GRANT SELECT, INSERT, UPDATE ON obligation_control_links TO app_obligations;
    END IF;
END $$;

COMMIT;
