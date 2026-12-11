-- Migration: 000037_governed_supersession.down.sql
-- Rolls back BR-17h WITHOUT deleting records (ZS-QA-001 §18): both tables are kept with their data. The lifecycle
-- guard on the request table is dropped (nothing in the rolled-back service writes it); the event table stays
-- append-only, so the audit history cannot be edited while rolled back. The up migration restores the guard.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_guard_run_supersession_request ON run_supersession_requests;
DROP FUNCTION IF EXISTS guard_run_supersession_request();

COMMIT;
