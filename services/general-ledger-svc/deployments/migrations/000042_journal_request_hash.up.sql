-- Migration: 000042_journal_request_hash.up.sql
--
-- Tracker ID-15: CreateJournal and CopyJournal use correlation_id as their idempotency key (the partial unique index on
-- (tenant_id, correlation_id)). A repeat used to return the first journal whatever the request said, so a client that reused a
-- correlation_id for a different journal was told it had succeeded. The request's hash is now recorded with the journal it created,
-- and a repeat with a different request is refused instead of replayed.
-- Nullable: journals written before this column, and journals written by other paths (reversals, corrections, event and kernel
-- postings, recurring instances), carry no hash. The handler decides what a missing hash means (domain.JournalHeader.AnswersCreate).
ALTER TABLE journal_headers ADD COLUMN request_hash CHAR(64);
