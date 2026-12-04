-- Payroll end-to-end grants for the local demo stack (DEMO DATA, not production policy).
--
-- Apply after seed-demo-rbac.ps1, against the authorization_svc database:
--   docker exec -i zoiko-postgres psql -U postgres -d authorization_svc -v ON_ERROR_STOP=1 < seed-payroll-e2e-rbac.sql
--
-- Idempotent: every row is an upsert keyed on its natural key.
--
-- Why three grants and not one: payroll's maker-checker rules need distinct people.
--   * CONSOLE_DEMO_OPERATOR (held by 3333 and 6666) prepares: workers, payees, the paying
--     account, the result, accounting, payment instructions, reconciliation runs.
--   * PAYROLL_PAYMENT_APPROVER (7777 and 8888, new) approves payments (two distinct approvers:
--     no approval threshold is configured, so every payment is high value - fail closed),
--     certifies reconciliation, waives liability exceptions and confirms settlement.
--     Neither holds the preparer bundles, so neither can approve their own work.
--   * PAYROLL_RUN_SERVICE (the payroll-run-svc service identity) reads Banking attempts and
--     payment status for the refresh loop, registers handed-off payments at payment-status,
--     posts the payroll journal to the ledger, and reads a run's statutory filings for the
--     close gate.
--   * Statutory filings: the operator registers and submits; an approver records the
--     authority's acknowledgement or rejection (filing-tracker refuses the submitter).
--
-- WFP_SOURCE_TRUST_MANAGE and WFP_RULE_MANIFEST_REGISTER are granted to the demo operator here
-- so the demo can register a source and a rule manifest. In production, who may do that is an
-- owner decision.

BEGIN;
SET LOCAL app.platform_scope = 'true';
SET LOCAL app.actor_id = '5eed0000-0000-4000-8000-00000000a001';
SET LOCAL app.reason = 'seed-payroll-e2e-rbac.sql: payroll end-to-end demo grants';

-- ── 1. More bundles on the demo operator role ────────────────────────────────
INSERT INTO permission_bundles (role_id, bundle_code, permitted_actions, active_flag) VALUES
 ('44444444-4444-4444-4444-444444444444', 'PAYROLL_WORKFORCE_SETUP',
  '["EMPLOYEE_CREATE","EMPLOYEE_VIEW","CONTRACT_VIEW","TAX_CALCULATE",
    "WFP_FINANCIAL_PROFILE_SYNC","WFP_FINANCIAL_PROFILE_VIEW","WFP_FINANCIAL_PROFILE_MANAGE","WFP_PAYEE_VERIFY",
    "COUNTERPARTY_CREATE","COUNTERPARTY_UPDATE"]', true),
 ('44444444-4444-4444-4444-444444444444', 'PAYROLL_PAYMENT_SETUP',
  '["TREASURY_ACCOUNT_REGISTER","BANK_ACCOUNT_VERIFY","TREASURY_POSITIONS_VIEW",
    "PAYMENT_INITIATE","PAYMENT_ATTEMPT_READ","PAYMENT_STATUS_READ"]', true),
 ('44444444-4444-4444-4444-444444444444', 'WFP_SETUP_CONSOLE',
  '["WFP_SOURCE_TRUST_MANAGE","WFP_RULE_MANIFEST_REGISTER","WFP_EVIDENCE_VIEW","WFP_DISPOSITION_CHECK"]', true),
 ('44444444-4444-4444-4444-444444444444', 'WFP_ACCOUNTING_CONSOLE',
  '["WFP_ACCOUNTING_CREATE","WFP_ACCOUNTING_SUBMIT","WFP_ACCOUNTING_VIEW","WFP_ACCOUNTING_RECONCILE"]', true),
 ('44444444-4444-4444-4444-444444444444', 'WFP_LIABILITY_CONSOLE',
  '["WFP_LIABILITY_VIEW","WFP_LIABILITY_RECOGNIZE","WFP_LIABILITY_RECONCILE","WFP_LIABILITY_CLASS_REGISTER"]', true),
 ('44444444-4444-4444-4444-444444444444', 'WFP_PAYMENT_OPS_CONSOLE',
  '["WFP_PAYMENT_LINK","WFP_BANKING_REFRESH","WFP_PAYMENT_INVALIDATE","WFP_PAYMENT_CANCEL"]', true),
 -- The ledger set-up the payroll journal needs (chart of accounts, account mappings). Checked on
 -- the platform scope, where the demo operator also holds this role.
 ('44444444-4444-4444-4444-444444444444', 'GL_PAYROLL_SETUP',
  '["COA_ACCOUNT_CREATE","COA_ACCOUNT_VIEW","COA_MAPPING_SET","COA_MAPPING_VIEW",
    "COA_MAPPING_CREATE","COA_MAPPING_APPROVE","COA_MAPPING_ACTIVATE","GL_POSTING_VIEW"]', true),
 -- Statutory filings for a payroll run: register the requirement and record its submission.
 -- Recording the authority's answer (confirm, reject) is left to the approver role below, so the
 -- person who sent a filing never records its acknowledgement.
 ('44444444-4444-4444-4444-444444444444', 'STATUTORY_FILING_CONSOLE',
  '["FILING_REQUIREMENT_CREATE","FILING_REQUIREMENT_READ","FILING_REQUIREMENT_UPDATE","FILING_SUBMIT"]', true)
ON CONFLICT (role_id, bundle_code) DO UPDATE
  SET permitted_actions = EXCLUDED.permitted_actions, active_flag = true;

-- ── 2. The approver role (7777, 8888) ────────────────────────────────────────
INSERT INTO roles (role_id, tenant_id, role_code, role_name, role_scope_type, active_flag, created_by_principal_id)
VALUES ('7a000000-0000-4000-8000-000000000001', '11111111-1111-1111-1111-111111111111',
        'PAYROLL_PAYMENT_APPROVER', 'Payroll payment approver (demo)', 'LEGAL_ENTITY', true,
        '5eed0000-0000-4000-8000-00000000a001')
ON CONFLICT (role_id) DO NOTHING;

INSERT INTO permission_bundles (role_id, bundle_code, permitted_actions, active_flag) VALUES
 ('7a000000-0000-4000-8000-000000000001', 'PAYROLL_APPROVER',
  '["PAYROLL_RUN_VIEW","PAYROLL_RUN_APPROVE","WFP_VIEW","WFP_RESULT_VIEW","WFP_PAYMENT_VIEW","WFP_PAYMENT_APPROVE","WFP_PAYMENT_APPROVE_HIGHVALUE",
    "WFP_RECON_VIEW","WFP_RECON_CERTIFY","WFP_CLOSE_GATE_VIEW","WFP_LIABILITY_VIEW","WFP_LIABILITY_EXCEPTION_WAIVE",
    "WFP_BANKING_VIEW","EMPLOYEE_VIEW","WFP_FINANCIAL_PROFILE_VIEW","TREASURY_POSITIONS_VIEW",
    "PAYMENT_STATUS_READ","PAYMENT_FINALITY_CONFIRM",
    "FILING_REQUIREMENT_READ","FILING_CONFIRM","FILING_REJECT"]', true)
ON CONFLICT (role_id, bundle_code) DO UPDATE
  SET permitted_actions = EXCLUDED.permitted_actions, active_flag = true;

-- ── 3. The payroll-run-svc service role ──────────────────────────────────────
INSERT INTO roles (role_id, tenant_id, role_code, role_name, role_scope_type, active_flag, created_by_principal_id)
VALUES ('7a000000-0000-4000-8000-000000000002', '11111111-1111-1111-1111-111111111111',
        'PAYROLL_RUN_SERVICE', 'payroll-run-svc service identity', 'LEGAL_ENTITY', true,
        '5eed0000-0000-4000-8000-00000000a001')
ON CONFLICT (role_id) DO NOTHING;

INSERT INTO permission_bundles (role_id, bundle_code, permitted_actions, active_flag) VALUES
 ('7a000000-0000-4000-8000-000000000002', 'PAYROLL_RUN_SERVICE',
  '["PAYMENT_ATTEMPT_READ","PAYMENT_STATUS_READ","PAYMENT_STATUS_INGEST",
    "GL_POSTING_EXECUTE","GL_POSTING_VIEW","GL_POSTING_REVERSE","FILING_REQUIREMENT_READ"]', true)
ON CONFLICT (role_id, bundle_code) DO UPDATE
  SET permitted_actions = EXCLUDED.permitted_actions, active_flag = true;

-- ── 4. Assignments on the demo legal entity ──────────────────────────────────
INSERT INTO principal_role_assignments
  (principal_role_assignment_id, principal_id, role_id, legal_entity_id, effective_from, assigned_by,
   approval_status, approved_by, approval_decided_at)
SELECT v.id::uuid, v.principal, v.role::uuid, '22222222-2222-2222-2222-222222222222',
       '2020-01-01T00:00:00Z', '5eed0000-0000-4000-8000-00000000a001',
       'APPROVED', '66666666-6666-6666-6666-666666666666', now()
FROM (VALUES
  ('7a000000-0000-4000-8000-0000000000a1', '77777777-7777-7777-7777-777777777777', '7a000000-0000-4000-8000-000000000001'),
  ('7a000000-0000-4000-8000-0000000000a2', '88888888-8888-8888-8888-888888888888', '7a000000-0000-4000-8000-000000000001'),
  ('7a000000-0000-4000-8000-0000000000a3', 'payroll-run-svc',                      '7a000000-0000-4000-8000-000000000002')
) AS v(id, principal, role)
ON CONFLICT (principal_role_assignment_id) DO NOTHING;

COMMIT;
