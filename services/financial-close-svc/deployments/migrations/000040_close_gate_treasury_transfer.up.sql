-- Migration 000040: treasury's close blockers become a close gate, set per tenant, legal entity and book like the others
-- (tracker TR-05c4; CTO directive ZS-FIN-CTO-002 T8 "Without approved in-transit policy, hold accounting exception and
-- block affected close", D4 option B; SPEC_DEVIATIONS B48). Gate TREASURY_TRANSFER: the settled cross-entity transfers
-- treasury-svc lists as blocking a legal entity's close (treasury B49). No mode is recorded here, so outside ENV=local
-- every entity's treasury gate is ENFORCE (default deny) until the Controller's readiness list records one.
ALTER TABLE close_gate_modes DROP CONSTRAINT IF EXISTS close_gate_modes_gate_check;
ALTER TABLE close_gate_modes ADD CONSTRAINT close_gate_modes_gate_check
    CHECK (gate IN ('FINANCIAL_CONTROL', 'SUBLEDGER_CONTROL', 'TREASURY_TRANSFER'));
