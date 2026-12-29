-- Migration 000034 down: refused once a fee policy or a transfer's fee basis is recorded.
ALTER TABLE transfer_fee_policies NO FORCE ROW LEVEL SECURITY;
ALTER TABLE treasury_transfers NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM transfer_fee_policies) OR EXISTS (SELECT 1 FROM treasury_transfers WHERE charge_bearer IS NOT NULL OR fee_policy_id IS NOT NULL) THEN
        RAISE EXCEPTION '000034 down refused: fee policies or transfer fee bases are recorded';
    END IF;
END $$;
ALTER TABLE treasury_transfers FORCE ROW LEVEL SECURITY;
DROP TRIGGER trg_guard_treasury_transfer_fee ON treasury_transfers;
DROP FUNCTION guard_treasury_transfer_fee();
ALTER TABLE treasury_transfers
    DROP CONSTRAINT treasury_transfers_bearer_known,
    DROP COLUMN max_payer_debit, DROP COLUMN additional_payer_debit, DROP COLUMN max_fee,
    DROP COLUMN fee_method, DROP COLUMN fee_policy_id, DROP COLUMN charge_bearer;
DROP TABLE transfer_fee_policies;
DROP FUNCTION guard_transfer_fee_policy();
