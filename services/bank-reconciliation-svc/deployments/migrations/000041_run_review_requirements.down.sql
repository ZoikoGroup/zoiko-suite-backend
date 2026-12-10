-- Migration: 000041_run_review_requirements.down.sql
-- Keeps the table and its rows (ZS-QA-001 §18); the append-only guard stays. The rolled-back service ignores it.

BEGIN;
SELECT 1;
COMMIT;
