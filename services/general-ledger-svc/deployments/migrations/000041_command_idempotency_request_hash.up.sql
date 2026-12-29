-- Migration: 000041_command_idempotency_request_hash.up.sql
--
-- Tracker ID-09: RunReconciliation and CreateBalanceSnapshot claim their Idempotency-Key in command_idempotency (000017), so a
-- retry returns the run or snapshot it already made. Those commands carry a body that the key alone does not identify: the
-- request's hash is recorded with the claim, and the same key with a different request is refused instead of replayed.
-- Nullable: the ACC-01/ACC-02 claims recorded before this column, and those commands, compare command and entity instead.
ALTER TABLE command_idempotency ADD COLUMN request_hash CHAR(64);
