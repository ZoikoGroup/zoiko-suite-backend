BEGIN;
DROP TRIGGER IF EXISTS trg_po_guard_contract_link ON purchase_orders;
DROP FUNCTION IF EXISTS po_guard_contract_link();
DROP INDEX IF EXISTS idx_purchase_orders_contract;
ALTER TABLE purchase_orders DROP COLUMN IF EXISTS contract_id;
COMMIT;
