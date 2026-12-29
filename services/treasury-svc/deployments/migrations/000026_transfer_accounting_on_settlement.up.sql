-- T8 containment (ZS-FIN-CTO-002, tracker TR-05a). A cross-entity transfer's
-- journal and intercompany pairing are recorded only once payment-status-svc
-- (BNK-07) has reported its payment settled. Before, Execute posted them as
-- soon as BNK-06 reported the attempt SUBMITTED: "Treat provider
-- SUBMITTED/ACCEPTED as instruction evidence, not execution."
--
-- accounting_basis records when a journal was posted. SETTLEMENT is written
-- by every posting from now on. Rows posted before this migration are not
-- rewritten (COMPLETED rows cannot change, and history is not edited): a
-- journal with no basis was posted at submission, which the service reports
-- as SUBMISSION. That is the inventory the directive asks for (P0).
ALTER TABLE treasury_transfers
    ADD COLUMN accounting_basis TEXT
        CONSTRAINT treasury_transfers_accounting_basis_known CHECK (accounting_basis IN ('SETTLEMENT')),
    ADD CONSTRAINT treasury_transfers_accounting_basis_has_journal
        CHECK (accounting_basis IS NULL OR source_journal_id <> '');

-- No journal or pairing step without settlement evidence. NOT VALID: a
-- transfer posted or paired at submission before this rule keeps its
-- history; any later write to such a row must either record its settlement
-- or move it on (returned), so the rule binds every new posting and pairing.
ALTER TABLE treasury_transfers
    ADD CONSTRAINT treasury_transfers_accounting_after_settlement
    CHECK (status NOT IN ('LEDGER_POSTED', 'INTERCOMPANY_PAIRED') OR settled_at IS NOT NULL) NOT VALID;

-- The inventory: journals posted at submission.
CREATE INDEX IF NOT EXISTS idx_treasury_transfers_submission_basis
    ON treasury_transfers (tenant_id, status)
    WHERE source_journal_id <> '' AND accounting_basis IS NULL;
