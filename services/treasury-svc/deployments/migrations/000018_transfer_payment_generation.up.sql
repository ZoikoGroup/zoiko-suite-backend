-- TR-06 (A24): a resubmitted transfer sends a new payment, not the old one.
-- Before, every BNK-06 attempt of a transfer used the transfer id as its
-- idempotency key, source reference and authorization id, so after
-- RETURNED -> RESUBMIT -> approval, BNK-06 handed back the original attempt
-- and no new payment was sent. Each resubmission is now a new payment
-- generation: generation 1 keeps the original keys (existing attempts stay
-- addressable), generation n > 1 uses "<transfer_id>:<n>".
--
-- ZS-SVC-E-001 §2 invariant 16 forbids a new attempt while the original is
-- unresolved. A return BNK-07 reported (TR-05) resolves it; a return an
-- operator recorded does not, so the next generation waits for BNK-07.
ALTER TABLE treasury_transfers
    ADD COLUMN payment_generation INTEGER NOT NULL DEFAULT 1,
    ADD COLUMN return_source      TEXT    NOT NULL DEFAULT '',
    ADD COLUMN prior_payment_open BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE treasury_transfers
    ADD CONSTRAINT treasury_transfers_payment_generation_positive CHECK (payment_generation >= 1),
    ADD CONSTRAINT treasury_transfers_return_source_known CHECK (return_source IN ('', 'BNK-07', 'OPERATOR'));
