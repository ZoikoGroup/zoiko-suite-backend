-- Migration: 001300_ar08_inbound_settlements.down.sql
DROP TABLE IF EXISTS ar08_inbound_dead_letters;
DROP TABLE IF EXISTS ar08_unidentified_cash;
DROP TABLE IF EXISTS ar08_inbound_settlements;
DROP TABLE IF EXISTS ar08_inbound_inbox;
DROP FUNCTION IF EXISTS ar08_guard_inbound_settlement();
