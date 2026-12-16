-- Reverses 000041. The request hashes are dropped; the claims themselves stay.
ALTER TABLE command_idempotency DROP COLUMN IF EXISTS request_hash;
