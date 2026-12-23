-- TR-15 (A26): a treasury transfer carries its value date and purpose.
-- ZS-SVC-E-001 BNK-09 required inputs: "source account; destination account;
-- amount; currency; value date; purpose; ..."; §2 invariant 21: "Treasury
-- transfer authorization binds exact source/destination/amount/currency/
-- value-date/purpose and is invalidated by protected-field change".
--
-- Transfers created before TR-15 have neither: value_date stays NULL (they
-- execute on submission, as before) and purpose ''. Their protected-field
-- hash, written without these fields, still verifies (treasury-svc's
-- versioned hash); a value date or purpose added to such a row without a new
-- hash does not.
ALTER TABLE treasury_transfers
    ADD COLUMN value_date DATE,
    ADD COLUMN purpose TEXT NOT NULL DEFAULT '',
    ADD CONSTRAINT treasury_transfers_purpose_length CHECK (char_length(purpose) <= 500);
