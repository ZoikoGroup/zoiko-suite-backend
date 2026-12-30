-- Migration: 000014_entry_created_by_workload.up.sql
--
-- TR-05b1 (CTO directive ZS-FIN-CTO-003 Q12, SPEC_DEVIATIONS B19): treasury-svc's workload now creates a settled
-- cross-entity transfer's pair itself. Q12: "persist verifier/accountable actor separately from service principal".
--
-- created_by_workload: the workload that created the pair (its service-account principal is the actor of the pair's
--   first transition and event); NULL when a person did, and on every pair created before this migration. Written
--   once: a pair's status moves (matched, acknowledged, disputed, ...), but who created it never changes.

ALTER TABLE intercompany_entries
    ADD COLUMN created_by_workload VARCHAR(128);

ALTER TABLE intercompany_entries
    ADD CONSTRAINT chk_intercompany_entry_workload CHECK (
        created_by_workload IS NULL OR (btrim(created_by_workload) <> '' AND created_by_workload = btrim(created_by_workload)));

CREATE OR REPLACE FUNCTION intercompany_entry_creator_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.created_by_workload IS DISTINCT FROM OLD.created_by_workload THEN
        RAISE EXCEPTION 'the workload that created an intercompany pair is written once' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER trigger_intercompany_entry_creator_immutable BEFORE UPDATE ON intercompany_entries
    FOR EACH ROW EXECUTE FUNCTION intercompany_entry_creator_immutable();
