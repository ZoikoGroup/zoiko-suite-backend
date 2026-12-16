-- Migration 000069: register the actions banking-connector-svc enforces for the inbound settlement record
-- (BNK-05 D5, CTO directive ZS-BNK05-CTO-001; owner sign-off pending; nothing calls these routes automatically).
-- Confirming a credit as settled starts the receipt chain, and reversing one is a compensating financial fact, so both are HIGH.
-- Who holds them is a role-design decision for the owners, so no role template or bundle is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('BANKING_INBOUND_SETTLEMENT_CONFIRM', 'LEGACY', 'HIGH', 'Enforced by banking-connector-svc: confirm a final bank credit as an inbound settlement and classify it (starts the AR receipt chain)'),
    ('BANKING_INBOUND_SETTLEMENT_REVERSE', 'LEGACY', 'HIGH', 'Enforced by banking-connector-svc: record the linked compensating reversal of a confirmed inbound settlement (never the confirmer)'),
    ('BANKING_INBOUND_SETTLEMENT_READ', 'LEGACY', 'STANDARD', 'Enforced by banking-connector-svc: read an inbound settlement record')
ON CONFLICT (action_name) DO NOTHING;
