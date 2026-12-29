-- Migration 000032 down: drops the version counters. Clients sending If-Match to these commands would then be refused by the code.
DROP TRIGGER IF EXISTS trg_prepayment_schedules_version ON prepayment_schedules;
DROP TRIGGER IF EXISTS trg_accrual_schedules_version ON accrual_schedules;
DROP FUNCTION IF EXISTS advance_schedule_version();
ALTER TABLE prepayment_schedules DROP COLUMN IF EXISTS version;
ALTER TABLE accrual_schedules DROP COLUMN IF EXISTS version;
