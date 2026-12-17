-- Migration 000073: register BANK_ACCOUNT_SENSITIVE_READ, enforced by treasury-svc (tracker TR-14, treasury A5).
-- ZS-SVC-E-001 BNK-01 permissions: "bank.account.read; bank.account.manage; bank.account.verify;
-- bank.account.sensitive.read; bank.account.close"; SoD: "sensitive identifier access requires purpose + step-up/JIT
-- policy". treasury-svc's real account-number read (GET /v1/treasury/accounts/{id}/account-number) checked
-- TOKEN_DETOKENIZE; it now asks for this action, with purpose and step-up, and key-management-svc still requires
-- TOKEN_DETOKENIZE of the same principal to detokenize. Risk tier HIGH: it reveals a real bank account number. Who holds
-- it is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('BANK_ACCOUNT_SENSITIVE_READ', 'LEGACY', 'HIGH', 'Enforced by treasury-svc: read a bank account''s real account number (BNK-01 bank.account.sensitive.read); needs a purpose and step-up or an approved just-in-time session, and is recorded')
ON CONFLICT (action_name) DO NOTHING;
