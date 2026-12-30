-- Reverses 000042. The request hashes are dropped; the journals themselves stay.
ALTER TABLE journal_headers DROP COLUMN IF EXISTS request_hash;
