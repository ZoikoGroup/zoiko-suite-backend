-- Migration 000061: register the Shadow Ledger actions general-ledger-svc enforces (Blueprint Phase 3, "Shadow Ledger
-- ... Equivalence Reports"). GL_SHADOW_LEDGER_COMPARE submits a legacy finance system's trial balance and records an
-- Equivalence Report against a validated ZoikoSuite trial balance; it writes evidence only, never to the ledger.
-- GL_SHADOW_LEDGER_READ reads reports and the equivalence success rate. Who holds them is a role-design decision, so
-- no role template is created.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('GL_SHADOW_LEDGER_COMPARE', 'LEGACY', 'STANDARD', 'Enforced by general-ledger-svc: record a Shadow Ledger Equivalence Report comparing a legacy trial balance with a validated trial balance dataset (evidence only; never posts)'),
    ('GL_SHADOW_LEDGER_READ',    'LEGACY', 'STANDARD', 'Enforced by general-ledger-svc: read Shadow Ledger Equivalence Reports and the shadow-equivalence success rate')
ON CONFLICT (action_name) DO NOTHING;
