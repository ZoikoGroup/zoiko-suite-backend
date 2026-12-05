DROP TABLE IF EXISTS workforce_console_outbox;
DROP TRIGGER IF EXISTS workforce_receipts_no_truncate ON workforce_decision_receipts;
DROP TRIGGER IF EXISTS workforce_receipts_no_update ON workforce_decision_receipts;
DROP TABLE IF EXISTS workforce_decision_receipts;
DROP FUNCTION IF EXISTS workforce_receipts_immutable();
DROP TABLE IF EXISTS workforce_actions;
