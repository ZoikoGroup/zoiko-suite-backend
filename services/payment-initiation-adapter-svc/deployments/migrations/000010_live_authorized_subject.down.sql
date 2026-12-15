-- Dropping the index only removes a guard; no data depends on it.
DROP INDEX IF EXISTS uq_payment_initiation_attempts_live_authorized_subject;
