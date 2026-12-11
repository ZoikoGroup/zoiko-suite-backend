-- Migration: 000043_effective_run_certificates.down.sql
-- Keeps both tables and their rows (ZS-QA-001 §18); the guards stay. The rolled-back service ignores them.

BEGIN;
SELECT 1;
COMMIT;
