-- LEG-09: ON_HOLD and ARCHIVED matter states, and an explicit access list.
--
-- ON_HOLD: a matter paused by a stay, standstill or the other side's inaction. It stays readable and editable;
-- the pause records why and which status to resume to. Its open deadlines are not counted overdue while it is
-- paused (derived on read, never stored).
--
-- ARCHIVED: a CLOSED matter put away. It leaves the default list, is read-only, and can only go back to CLOSED by
-- an explicit unarchive; it cannot be reopened directly.
--
-- Access list: named principals, each with a role (VIEW or EDIT) and an optional end date, who may see a
-- restricted matter in addition to its opener and its counsel. A grant is never edited; revoking records who and
-- why, and the grant stays in the history.

ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_status;
ALTER TABLE legal_matters ADD CONSTRAINT ck_matter_status CHECK (status IN ('OPEN','ACTIVE','SETTLING','ON_HOLD','CLOSED','ARCHIVED'));
ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_closed;
ALTER TABLE legal_matters ADD CONSTRAINT ck_matter_closed CHECK ((status IN ('CLOSED','ARCHIVED')) = (closed_at IS NOT NULL AND COALESCE(close_basis,'') <> ''));

ALTER TABLE legal_matters ADD COLUMN IF NOT EXISTS hold_reason    TEXT;
ALTER TABLE legal_matters ADD COLUMN IF NOT EXISTS held_by        TEXT;
ALTER TABLE legal_matters ADD COLUMN IF NOT EXISTS held_at        TIMESTAMPTZ;
ALTER TABLE legal_matters ADD COLUMN IF NOT EXISTS resume_status  TEXT;
ALTER TABLE legal_matters ADD COLUMN IF NOT EXISTS archived_by    TEXT;
ALTER TABLE legal_matters ADD COLUMN IF NOT EXISTS archived_at    TIMESTAMPTZ;
ALTER TABLE legal_matters ADD COLUMN IF NOT EXISTS archive_reason TEXT;
ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_paused;
ALTER TABLE legal_matters ADD CONSTRAINT ck_matter_paused CHECK ((status = 'ON_HOLD') =
    (held_at IS NOT NULL AND COALESCE(held_by,'') <> '' AND COALESCE(hold_reason,'') <> '' AND resume_status IN ('OPEN','ACTIVE','SETTLING')));
ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_archived;
ALTER TABLE legal_matters ADD CONSTRAINT ck_matter_archived CHECK ((status = 'ARCHIVED') =
    (archived_at IS NOT NULL AND COALESCE(archived_by,'') <> '' AND COALESCE(archive_reason,'') <> ''));

-- An archived matter can only be unarchived back to CLOSED. Nothing else about it moves.
CREATE OR REPLACE FUNCTION legal_matter_status_guard() RETURNS trigger AS $$
BEGIN
    IF OLD.status = 'ARCHIVED' AND NEW.status NOT IN ('ARCHIVED','CLOSED') THEN
        RAISE EXCEPTION 'legal_matters: an archived matter can only be unarchived to CLOSED';
    END IF;
    IF OLD.status = 'ARCHIVED' AND NEW.status = 'ARCHIVED' AND NEW.privilege_class IS DISTINCT FROM OLD.privilege_class THEN
        RAISE EXCEPTION 'legal_matters: an archived matter is read-only';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_legal_matters_status_guard ON legal_matters;
CREATE TRIGGER trg_legal_matters_status_guard BEFORE UPDATE ON legal_matters
    FOR EACH ROW EXECUTE FUNCTION legal_matter_status_guard();

CREATE TABLE IF NOT EXISTS legal_matter_access (
    access_id     TEXT        NOT NULL,
    tenant_id     TEXT        NOT NULL,
    matter_id     TEXT        NOT NULL,
    principal_id  TEXT        NOT NULL,
    role          TEXT        NOT NULL,
    access_from   DATE        NOT NULL,
    access_until  DATE,
    reason        TEXT        NOT NULL,
    granted_by    TEXT        NOT NULL,
    granted_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_by    TEXT,
    revoked_at    TIMESTAMPTZ,
    revoke_reason TEXT,
    PRIMARY KEY (access_id, tenant_id),
    CONSTRAINT fk_matter_access FOREIGN KEY (matter_id, tenant_id) REFERENCES legal_matters (matter_id, tenant_id),
    CONSTRAINT ck_matter_access_role CHECK (role IN ('VIEW','EDIT')),
    CONSTRAINT ck_matter_access_window CHECK (access_until IS NULL OR access_until >= access_from),
    CONSTRAINT ck_matter_access_reason CHECK (COALESCE(reason,'') <> ''),
    CONSTRAINT ck_matter_access_revoked CHECK ((revoked_at IS NULL) = (COALESCE(revoked_by,'') = '')
        AND (revoked_at IS NULL OR COALESCE(revoke_reason,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_matter_access_matter ON legal_matter_access (tenant_id, matter_id);
CREATE INDEX IF NOT EXISTS idx_matter_access_principal ON legal_matter_access (tenant_id, principal_id) WHERE revoked_at IS NULL;

CREATE OR REPLACE FUNCTION legal_matter_access_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'legal_matter_access is append-only: rows are never deleted';
    END IF;
    IF NEW.matter_id IS DISTINCT FROM OLD.matter_id OR NEW.principal_id IS DISTINCT FROM OLD.principal_id
       OR NEW.role IS DISTINCT FROM OLD.role OR NEW.access_from IS DISTINCT FROM OLD.access_from
       OR NEW.access_until IS DISTINCT FROM OLD.access_until OR NEW.reason IS DISTINCT FROM OLD.reason
       OR NEW.granted_by IS DISTINCT FROM OLD.granted_by OR NEW.granted_at IS DISTINCT FROM OLD.granted_at THEN
        RAISE EXCEPTION 'legal_matter_access: a grant cannot be edited; revoke it and grant again';
    END IF;
    IF OLD.revoked_at IS NOT NULL THEN
        RAISE EXCEPTION 'legal_matter_access: a revoked grant is final';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_legal_matter_access_guard ON legal_matter_access;
CREATE TRIGGER trg_legal_matter_access_guard BEFORE UPDATE OR DELETE ON legal_matter_access
    FOR EACH ROW EXECUTE FUNCTION legal_matter_access_guard();

ALTER TABLE legal_matter_access ENABLE ROW LEVEL SECURITY;
ALTER TABLE legal_matter_access FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS legal_matter_access_tenant_isolation ON legal_matter_access;
CREATE POLICY legal_matter_access_tenant_isolation ON legal_matter_access FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
