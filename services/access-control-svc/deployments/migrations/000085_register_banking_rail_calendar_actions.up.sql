-- Migration 000085: register the rail calendar profile actions enforced by banking-connector-svc (CTO directive
-- ZS-FIN-CTO-003 Q4, ZS-FIN-CTO-002 T3, tracker TR-15b4a). Banking Operations proposes the certified calendar of the
-- payments one bank makes in one currency (time zone, cut-off, value-date guarantee, exceptional closures, a pinned
-- REF-10 holiday calendar version, a finite window); another principal approves, rejects or revokes it, and the service
-- also refuses an approval by the proposer. An approved profile decides whether a payment may be approved and
-- dispatched for a date, so approving is HIGH. Reading the profiles and asking the eligibility of a date is STANDARD.
-- Who holds them is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('BANKING_RAIL_CALENDAR_MANAGE', 'LEGACY', 'STANDARD', 'Enforced by banking-connector-svc: propose a rail calendar profile for a bank and currency (time zone, cut-off, value-date guarantee, closures, pinned REF-10 holiday calendar version, certified window) with its evidence; takes effect only when another principal approves'),
    ('BANKING_RAIL_CALENDAR_APPROVE', 'LEGACY', 'HIGH', 'Enforced by banking-connector-svc: approve, reject or revoke a rail calendar profile; never one the approver proposed. An approved profile decides whether a payment may be approved and dispatched for a date'),
    ('BANKING_RAIL_CALENDAR_READ', 'LEGACY', 'STANDARD', 'Enforced by banking-connector-svc: read rail calendar profiles and ask whether a payment may execute on a date')
ON CONFLICT (action_name) DO NOTHING;
