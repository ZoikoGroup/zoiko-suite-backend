-- Migration: 000039_certificate_period_authorization.down.sql
-- Keeps the column and its data (ZS-QA-001 §18): nothing is dropped. The rolled-back service ignores it.

BEGIN;
SELECT 1;
COMMIT;
