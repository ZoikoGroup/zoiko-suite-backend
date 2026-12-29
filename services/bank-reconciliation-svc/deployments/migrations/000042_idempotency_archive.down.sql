-- Migration: 000042_idempotency_archive.down.sql
-- Keeps both tables and their rows (ZS-QA-001 §18); the append-only guards stay. The rolled-back service ignores them.

BEGIN;
SELECT 1;
COMMIT;
