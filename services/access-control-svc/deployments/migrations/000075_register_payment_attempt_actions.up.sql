-- Migration 000075: register the BNK-06 attempt actions enforced by payment-initiation-adapter-svc (tracker PY-03,
-- payment-initiation-adapter B17). The spec's BNK-06 permissions are "payment.initiate; payment.attempt.read;
-- payment.attempt.resolve; payment.cancel.presubmit"; the service checks them under this platform's SCREAMING_SNAKE_CASE
-- names. PAYMENT_INITIATE was registered by 000008; the other three never were, so no bundle could name them and every
-- check was denied (reads, cancels and ambiguous-payment resolution were unusable outside tests).
-- CTO directive ZS-FIN-CTO-002 P1: resolving an ambiguous payment is two people's. Proposing an outcome and reviewing
-- (confirming or declining) another person's proposal are both PAYMENT_ATTEMPT_RESOLVE, the spec's single permission;
-- the service and its database refuse a reviewer who is the payment's creator or the proposer. A confirmed outcome
-- tells payment-status-svc a payment was or was not sent, so it is HIGH. Who holds these is a role-design decision, so
-- no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('PAYMENT_ATTEMPT_READ', 'LEGACY', 'STANDARD', 'Enforced by payment-initiation-adapter-svc: read a payment initiation attempt (BNK-06 payment.attempt.read), its history, provider receipts and resolution proposals'),
    ('PAYMENT_ATTEMPT_RESOLVE', 'LEGACY', 'HIGH', 'Enforced by payment-initiation-adapter-svc: propose, confirm or decline the outcome of an ambiguous (PENDING_UNKNOWN) payment attempt, query the provider, or quarantine an attempt (BNK-06 payment.attempt.resolve); a proposal takes effect only when a second principal, neither the creator nor the proposer, confirms it'),
    ('PAYMENT_CANCEL_PRESUBMIT', 'LEGACY', 'STANDARD', 'Enforced by payment-initiation-adapter-svc: cancel a payment initiation attempt before it is sent to the provider (BNK-06 payment.cancel.presubmit)')
ON CONFLICT (action_name) DO NOTHING;
