-- Rollback of 014: drops inbound settlement confirmations. Safe only while no consumer has acted on a confirmed settlement
-- (AR-08 receipts reference settlement ids); the events already published are facts and are not recalled.
BEGIN;
DROP TABLE IF EXISTS bank_inbound_settlement_reversals;
DROP TABLE IF EXISTS bank_inbound_settlements;
DROP FUNCTION IF EXISTS reject_inbound_settlement_mutation();
COMMIT;
