-- Migration 000032 down: refused once a transfer type or an enablement is recorded (reverting would erase which type
-- an approval bound and which enablement it relied on).
ALTER TABLE transfer_type_enablements NO FORCE ROW LEVEL SECURITY;
ALTER TABLE treasury_transfers NO FORCE ROW LEVEL SECURITY;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM transfer_type_enablements) OR EXISTS (SELECT 1 FROM treasury_transfers WHERE transfer_type IS NOT NULL) THEN
        RAISE EXCEPTION '000032 down refused: transfer types or type enablements are recorded';
    END IF;
END $$;

ALTER TABLE treasury_transfers FORCE ROW LEVEL SECURITY;

DROP TRIGGER trg_guard_treasury_transfer_type ON treasury_transfers;
DROP FUNCTION guard_treasury_transfer_type();
ALTER TABLE treasury_transfers
    DROP CONSTRAINT treasury_transfers_type_known,
    DROP COLUMN target_type_enablement_id,
    DROP COLUMN source_type_enablement_id,
    DROP COLUMN transfer_type;
DROP TABLE transfer_type_enablements;
DROP FUNCTION guard_transfer_type_enablement();
