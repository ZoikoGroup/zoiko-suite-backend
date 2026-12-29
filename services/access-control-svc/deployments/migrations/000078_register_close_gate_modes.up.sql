-- Migration 000078: register the close gate mode actions enforced by financial-close-svc (CTO directive ZS-FIN-CTO-002
-- D4, tracker PC-05b). A close gate (financial controls, subledger controls) is set OFF, OBSERVE or ENFORCE per legal
-- entity and book. Requesting a mode and approving or rejecting one are separate actions so a role can hold one without
-- the other; the service also refuses an approval by the requester. An approved mode decides whether a period can close
-- with uncertified controls, so approving is HIGH. Who holds them is a role-design decision, so no role template is
-- created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CLOSE_GATE_MODE_MANAGE', 'LEGACY', 'STANDARD', 'Enforced by financial-close-svc: request a close gate mode (OFF, OBSERVE or ENFORCE) for a legal entity, book and gate, with a reason, a provisional end date for OFF/OBSERVE and a change-control reference for a weakening; takes effect only when another principal approves'),
    ('CLOSE_GATE_MODE_APPROVE', 'LEGACY', 'HIGH', 'Enforced by financial-close-svc: approve or reject a close gate mode request; never one the approver requested. An approved mode decides whether a period close is blocked by uncertified controls'),
    ('CLOSE_GATE_MODE_VIEW', 'LEGACY', 'STANDARD', 'Enforced by financial-close-svc: read the close gate mode history of a legal entity and the modes its close currently applies')
ON CONFLICT (action_name) DO NOTHING;
