-- Migration 000070: register the action bank-reconciliation-svc enforces for the idempotency administration routes
-- (BNK-05 D7, CTO directive ZS-BNK05-CTO-001; owner sign-off pending; the routes are off unless BANKREC_IDEMPOTENCY_ADMIN=true).
-- Placing or releasing a legal hold on archived command records, and reading the archive's integrity and storage figures, are HIGH
-- risk administrative acts over financial evidence. Who holds it is the Retention owner's and Legal/Privacy's decision, so no role
-- template or bundle is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('BANKREC_IDEMPOTENCY_ADMIN', 'LEGACY', 'HIGH', 'Enforced by bank-reconciliation-svc: place or release a legal hold on archived command records, verify the idempotency archive, read its retention figures')
ON CONFLICT (action_name) DO NOTHING;
