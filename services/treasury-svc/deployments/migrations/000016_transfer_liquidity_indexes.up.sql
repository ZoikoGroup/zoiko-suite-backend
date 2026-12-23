-- TR-02 (A27): a treasury transfer's liquidity is decided inside the
-- transaction that puts it in flight, under a per-account advisory lock,
-- from two reads that ran without an index before:
--   * the source account's latest balance (cash_balances, newest first by
--     statement date then arrival), and
--   * the sum of the account's other transfers in flight
--     (treasury_transfers by source account and status).
-- Without these both are scans of every tenant's rows while the lock is
-- held. Plain CREATE INDEX: golang-migrate runs each file in a transaction,
-- where CONCURRENTLY is not allowed, so writes to the two tables wait while
-- the indexes build.
CREATE INDEX IF NOT EXISTS idx_cash_balances_account_latest
    ON cash_balances (tenant_id, bank_account_id, as_of_timestamp DESC, created_at DESC, balance_id DESC);

CREATE INDEX IF NOT EXISTS idx_treasury_transfers_source_status
    ON treasury_transfers (tenant_id, source_bank_account_id, status);
