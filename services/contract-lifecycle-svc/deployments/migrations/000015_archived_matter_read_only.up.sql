-- LEG-09: an archived matter is fully read-only, enforced in the database as well as in the service.
--
-- 000014 stopped an archived matter's own row moving anywhere but CLOSED. This closes the rest: nothing can be
-- added to, or completed on, an archived matter's counsel, issues, deadlines, evidence, hold requests or access
-- list. Two things stay open on purpose:
--   * the history (legal_matter_events), because archiving and unarchiving are themselves recorded there;
--   * revoking an access grant, because taking access away only reduces exposure and must not wait for the matter
--     to be unarchived.
-- A hold request's outcome (the UPDATE that records the retention registry's answer) is also left alone, so a request
-- already in flight when the matter was archived can still be finished.

CREATE OR REPLACE FUNCTION legal_matter_archived_guard() RETURNS trigger AS $$
DECLARE s TEXT;
BEGIN
    SELECT status INTO s FROM legal_matters WHERE matter_id = NEW.matter_id AND tenant_id = NEW.tenant_id;
    IF s = 'ARCHIVED' THEN
        RAISE EXCEPTION '% on an archived matter: an archived matter is read-only; unarchive it first', TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_legal_matter_counsel_archived ON legal_matter_counsel;
CREATE TRIGGER trg_legal_matter_counsel_archived BEFORE INSERT OR UPDATE ON legal_matter_counsel
    FOR EACH ROW EXECUTE FUNCTION legal_matter_archived_guard();
DROP TRIGGER IF EXISTS trg_legal_matter_issues_archived ON legal_matter_issues;
CREATE TRIGGER trg_legal_matter_issues_archived BEFORE INSERT OR UPDATE ON legal_matter_issues
    FOR EACH ROW EXECUTE FUNCTION legal_matter_archived_guard();
DROP TRIGGER IF EXISTS trg_legal_matter_deadlines_archived ON legal_matter_deadlines;
CREATE TRIGGER trg_legal_matter_deadlines_archived BEFORE INSERT OR UPDATE ON legal_matter_deadlines
    FOR EACH ROW EXECUTE FUNCTION legal_matter_archived_guard();
DROP TRIGGER IF EXISTS trg_legal_matter_evidence_archived ON legal_matter_evidence;
CREATE TRIGGER trg_legal_matter_evidence_archived BEFORE INSERT OR UPDATE ON legal_matter_evidence
    FOR EACH ROW EXECUTE FUNCTION legal_matter_archived_guard();
DROP TRIGGER IF EXISTS trg_legal_matter_hold_requests_archived ON legal_matter_hold_requests;
CREATE TRIGGER trg_legal_matter_hold_requests_archived BEFORE INSERT ON legal_matter_hold_requests
    FOR EACH ROW EXECUTE FUNCTION legal_matter_archived_guard();
DROP TRIGGER IF EXISTS trg_legal_matter_access_archived ON legal_matter_access;
CREATE TRIGGER trg_legal_matter_access_archived BEFORE INSERT ON legal_matter_access
    FOR EACH ROW EXECUTE FUNCTION legal_matter_archived_guard();
