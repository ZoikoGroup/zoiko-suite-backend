-- A purchase order may be placed under a contract: the contract is the
-- commitment, the order is what is called off against it. contract_id is a
-- reference to contract-lifecycle-svc's contract (a different service's table,
-- so there is no foreign key); the handler verifies it exists, belongs to the
-- same tenant and legal entity and is in force before accepting it.
--
-- The link is set while the order is a DRAFT and never changes after, so the
-- commitment an approved order was approved under cannot be swapped. An
-- amendment passes back through DRAFT, where it can still be corrected.
BEGIN;

ALTER TABLE purchase_orders ADD COLUMN IF NOT EXISTS contract_id TEXT;

CREATE INDEX IF NOT EXISTS idx_purchase_orders_contract
    ON purchase_orders (tenant_id, contract_id) WHERE contract_id IS NOT NULL;

CREATE OR REPLACE FUNCTION po_guard_contract_link() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.contract_id IS DISTINCT FROM OLD.contract_id AND OLD.po_status <> 'DRAFT' THEN
        RAISE EXCEPTION 'the contract of purchase order % cannot change while it is % (amend it back to DRAFT first)',
            OLD.purchase_order_id, OLD.po_status;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_po_guard_contract_link ON purchase_orders;
CREATE TRIGGER trg_po_guard_contract_link
    BEFORE UPDATE ON purchase_orders
    FOR EACH ROW EXECUTE FUNCTION po_guard_contract_link();

COMMIT;
