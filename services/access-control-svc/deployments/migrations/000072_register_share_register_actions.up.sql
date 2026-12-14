-- Migration 000072: register the actions corporate-actions-svc enforces for the LEG-03 share / ownership register.
-- A share transaction is proposed, approved by a principal other than the proposer (checked in the service), taken into
-- effect, then registered. Each step is its own action so different roles can hold them. Certifying an ownership snapshot
-- is separate again, and reading the register is separate from all of them. Who holds these is a role-design decision,
-- so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('SHARE_CLASS_CREATE',         'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: create a share class with its authorised quantity for a legal entity'),
    ('SHARE_TRANSACTION_PROPOSE',  'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: propose a share issue, transfer or cancellation, or file a reversal that corrects one'),
    ('SHARE_TRANSACTION_APPROVE',  'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: approve a proposed share transaction; the approver cannot be the proposer'),
    ('SHARE_TRANSACTION_EFFECT',   'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: take an approved share transaction into effect, after the register invariants are checked'),
    ('SHARE_TRANSACTION_REGISTER', 'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: record an effective share transaction in the register with its register reference'),
    ('SHARE_REGISTER_READ',        'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: read share classes, share transactions, the cap table, holder positions and ownership snapshots'),
    ('OWNERSHIP_SNAPSHOT_CERTIFY', 'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: certify the cap table of a legal entity at a date as an immutable ownership snapshot')
ON CONFLICT (action_name) DO NOTHING;
