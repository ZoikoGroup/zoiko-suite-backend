-- Migration: 000038_certificate_authority_evidence.down.sql
-- Rolls back BR-17j WITHOUT deleting records (ZS-QA-001 §18): the table and its rows are kept, still append-only.
-- Nothing in the rolled-back service writes it; the up migration is re-runnable.

BEGIN;
SELECT 1;
COMMIT;
