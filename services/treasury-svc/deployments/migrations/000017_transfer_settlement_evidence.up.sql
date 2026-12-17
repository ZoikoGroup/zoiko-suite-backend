-- TR-05 (A23): a treasury transfer is COMPLETED only on BNK-07 settlement.
-- ZS-SVC-E-001 §2 invariant 18: "Payment initiation does not equal payment
-- settlement". §8: Settled is "authoritative rail/provider/bank evidence
-- satisfies configured finality definition". Before, a transfer became
-- COMPLETED as soon as BNK-06 reported the attempt SUBMITTED.
--
-- The settlement evidence payment-status-svc (BNK-07) reports is kept on
-- the transfer: when it settled, BNK-07's payment id, and the finality
-- source (provider callback, bank statement, manual confirmation).
ALTER TABLE treasury_transfers
    ADD COLUMN settled_at                 TIMESTAMPTZ,
    ADD COLUMN settlement_payment_id      TEXT NOT NULL DEFAULT '',
    ADD COLUMN settlement_finality_source TEXT NOT NULL DEFAULT '';

-- A transfer reaches COMPLETED only with its settlement evidence. NOT VALID:
-- transfers completed before TR-05 (at submission) have none and keep their
-- history; COMPLETED rows can no longer change (reject_terminal_transfer_
-- mutation), so the rule binds every completion from now on.
ALTER TABLE treasury_transfers
    ADD CONSTRAINT treasury_transfers_completed_is_settled
    CHECK (status <> 'COMPLETED' OR settled_at IS NOT NULL) NOT VALID;
