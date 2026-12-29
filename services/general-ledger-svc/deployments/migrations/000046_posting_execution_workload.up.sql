-- Migration: 000046_posting_execution_workload.up.sql
--
-- Tracker TR-05b1 (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B36). treasury-svc's workload now posts a settled
-- cross-entity transfer's own journal as an ordinary accounting event. Q12: "system-generated settlement records
-- provider evidence and authorization lineage"; "persist verifier/accountable actor separately from service
-- principal".
--
-- created_by_workload: the workload that recorded the execution as created_by_principal_id (its service-account
--   principal); NULL when a person did, and on every execution recorded before this migration.
-- lineage: a workload's ordinary event's authorization lineage and evidence ({"authorizations": [{role,
--   principal_id}, ...], "evidence": [{kind, ref}, ...]}, each list non-empty); only ever with a workload.
--
-- Both are written once, at insert: an execution's status moves (SUBMITTED, COMMITTED, FAILED, a reprocess claim),
-- but who recorded it and on what authority never changes.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE posting_executions
    ADD COLUMN created_by_workload VARCHAR(128),
    ADD COLUMN lineage             JSONB;

ALTER TABLE posting_executions
    ADD CONSTRAINT posting_execution_workload CHECK (
        created_by_workload IS NULL OR (btrim(created_by_workload) <> '' AND created_by_workload = btrim(created_by_workload))),
    -- COALESCE: a missing key reads as NULL, and a CHECK that evaluates to NULL passes.
    ADD CONSTRAINT posting_execution_lineage CHECK (
        lineage IS NULL OR COALESCE(
            created_by_workload IS NOT NULL
            AND jsonb_typeof(lineage) = 'object'
            AND jsonb_typeof(lineage -> 'authorizations') = 'array' AND jsonb_array_length(lineage -> 'authorizations') > 0
            AND jsonb_typeof(lineage -> 'evidence') = 'array' AND jsonb_array_length(lineage -> 'evidence') > 0, false));

CREATE OR REPLACE FUNCTION posting_execution_provenance_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.created_by_workload IS DISTINCT FROM OLD.created_by_workload OR NEW.lineage IS DISTINCT FROM OLD.lineage THEN
        RAISE EXCEPTION 'a posting execution''s workload and lineage are written once' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER trg_posting_execution_provenance_immutable BEFORE UPDATE ON posting_executions
    FOR EACH ROW EXECUTE FUNCTION posting_execution_provenance_immutable();

COMMIT;
