-- Migration 000099: directive ZS-LEG-DEC-083 B9 / Q8 (user decision 28 Dec 2026), E5 pattern (see 000098).
--
-- The person who DECIDES (approves or declines) a queued dispute withdrawal review must use an action that is DISTINCT from the one that
-- requested the withdrawal. Today both obligation-tracking-svc routes
--   POST /v1/obligation-disputes/{dispute_id}/withdrawal-reviews/{review_id}/approve
--   POST /v1/obligation-disputes/{dispute_id}/withdrawal-reviews/{review_id}/decline
-- enforce OBLIGATION_DISPUTE_WITHDRAW, the same action as the withdrawal request.
--
-- OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE is registered here as PROPOSED, not IAM-reviewed (the tier is a suggestion): deny-by-default, no role
-- template, no bundle, no grant, no OR fallback, so no principal holds it until IAM maps it. obligation-tracking-svc enforces it INSTEAD of
-- OBLIGATION_DISPUTE_WITHDRAW only when LEGAL_SPLIT_ACTIONS_ENFORCED=true (default false = legacy action, unchanged). The maker-checker rule
-- (the decider differs from the requester) stays in the service either way.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('OBLIGATION_DISPUTE_WITHDRAWAL_REVIEW_DECIDE', 'LEGACY', 'HIGH', 'PROPOSED split (directive B9, E5 pattern), not IAM-reviewed (tier is a suggestion). Intended for obligation-tracking-svc POST /v1/obligation-disputes/{id}/withdrawal-reviews/{review_id}/approve and /decline, which today enforce OBLIGATION_DISPUTE_WITHDRAW. Not conferred by WITHDRAW. Enforced only when LEGAL_SPLIT_ACTIONS_ENFORCED=true')
ON CONFLICT (action_name) DO NOTHING;
