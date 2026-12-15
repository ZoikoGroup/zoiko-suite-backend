-- Migration: 000040_idempotency_authz_checks.down.sql
-- Keeps the column and its data (ZS-QA-001 §18). The rolled-back service ignores it.

BEGIN;
SELECT 1;
COMMIT;
