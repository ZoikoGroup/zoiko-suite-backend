-- Migration 000005: the compensation fields the store already reads and writes.
--
-- Commit 1aa63da05 (monolith alignment) added basic_salary and ctc to the
-- employee record in code (domain, store, events) without a migration, so every
-- create, read and update failed with 'column "basic_salary" does not exist'.
-- Both are optional and nullable: no existing row gains a value.

ALTER TABLE employees ADD COLUMN IF NOT EXISTS basic_salary NUMERIC(18, 2);
ALTER TABLE employees ADD COLUMN IF NOT EXISTS ctc NUMERIC(18, 2);
