-- Migration 000098: directive ZS-LEG-DEC-083 items E3 and E5 (APPROVED FOR FOUNDER DEVELOPMENT, PRODUCTION NO-GO; ratification unsigned).
--
-- (1) E3 re-tier. The real risk enum is STANDARD / HIGH / CRITICAL (permission_definitions.risk_tier CHECK, migration 000008); no new tier is
--     invented. All WRITE actions registered by 000096 and 000097 become CRITICAL (CAP_TABLE_CERTIFICATION_REVOKE HIGH -> CRITICAL; the five
--     CONTAINMENT_TENANT_WIDE_* writes are already CRITICAL and are asserted, not changed). CONTAINMENT_TENANT_WIDE_READ STANDARD -> HIGH.
--     OWNERSHIP_SNAPSHOT_CERTIFY (existing action, 000072, STANDARD) is NOT touched: the directive makes it CRITICAL only "when enabling legal
--     acts", which is undefined (needs decision).
--     Step-up authentication, SoD and evidence for critical writes are enforced by the enforcing services and authorization-svc, not here.
-- (2) Four new PROPOSED actions (E3/E4/D4/D5). Deny-by-default: no role template, no bundle, no grant, no OR fallback. Tiers are SUGGESTIONS
--     (same rule as E3: a write is CRITICAL), not IAM-reviewed.
-- (3) E5 split. Six of the eight previously unregistered candidate aliases are verified as materially distinct from the broad action their route
--     enforces today, and are registered here, granted to nothing. Nothing is enforced by any service yet; each service change is a separate,
--     coordinated adapter (see LEGAL_E5_ACTION_SPLIT_INVENTORY.md). Not registered: SHARE_FILING_CALLBACK_RECORD (the callback route enforces no ACL
--     action, it is authenticated by signature and workload identity) and LICENCE_DEADLINE_PREVIEW (read-only; it already uses OBLIGATION_READ, which
--     is separate from evaluate, so there is nothing to split).
UPDATE permission_definitions SET risk_tier = 'CRITICAL', updated_at = now()
 WHERE action_name = 'CAP_TABLE_CERTIFICATION_REVOKE' AND risk_tier <> 'CRITICAL';
UPDATE permission_definitions SET risk_tier = 'HIGH', updated_at = now()
 WHERE action_name = 'CONTAINMENT_TENANT_WIDE_READ' AND risk_tier <> 'HIGH';

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CAP_TABLE_CERTIFICATION_SUSPEND',        'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Directive E4: urgent protective suspension of reliance on a cap-table certification by an authorized officer, with reason and evidence; independently reviewed afterwards. Not conferred by APPROVE, REVOKE or OWNERSHIP_SNAPSHOT_CERTIFY. Enforcement is a separate service change'),
    ('CAP_TABLE_CERTIFICATION_REVOKE_APPROVE', 'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Directive E4: checker of a permanent cap-table certification revocation or correction (maker-checker); must differ from the REVOKE maker. Not conferred by REVOKE or SUSPEND. Enforcement is a separate service change'),
    ('OBLIGATION_DISPUTE_ESCALATE_URGENT',     'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Directive D4: expedited dispute escalation route; does not change the due date. Not conferred by OBLIGATION_DISPUTE_ESCALATE. Enforcement is a separate service change'),
    ('OBLIGATION_DISPUTE_REMEDY_FULFIL',       'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Directive D5: record that an ordered remedy was fulfilled (ordered and fulfilled are separate states). Not conferred by OBLIGATION_DISPUTE_RESOLVE. Enforcement is a separate service change')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('OBLIGATION_DISPUTE_DEADLINE_OVERRIDE',  'LEGACY', 'CRITICAL', 'PROPOSED split (directive E5), not IAM-reviewed. Intended for obligation-tracking-svc POST /v1/obligation-disputes/{id}/deadline-override, which today enforces OBLIGATION_DISPUTE_RESOLVE. Not conferred by RESOLVE. Enforcement is a separate service change'),
    ('OBLIGATION_DISPUTE_RECONCILE',          'LEGACY', 'HIGH',     'PROPOSED split (directive E5), not IAM-reviewed. Intended for obligation-tracking-svc POST /v1/obligation-disputes/{id}/reconcile, which today enforces OBLIGATION_DISPUTE_REVIEW. Not conferred by REVIEW. Enforcement is a separate service change'),
    ('REGISTER_EVIDENCE_SUPERSEDE_APPROVE',   'LEGACY', 'HIGH',     'PROPOSED split (directive E5), not IAM-reviewed. Intended for corporate-actions-svc approval of an evidence-link supersession, which today enforces REGISTER_EVIDENCE_RECORD. Not conferred by RECORD. Enforcement is a separate service change'),
    ('SHARE_FILING_REVIEW',                   'LEGACY', 'HIGH',     'PROPOSED split (directive E5), not IAM-reviewed. Intended for corporate-actions-svc share-filing acknowledgement reviews, which today enforce SHARE_FILING_ACKNOWLEDGE. Not conferred by ACKNOWLEDGE. Enforcement is a separate service change'),
    ('SHARE_FILING_RESOLVE',                  'LEGACY', 'HIGH',     'PROPOSED split (directive E5), not IAM-reviewed. Intended for corporate-actions-svc share-filing resolve (never received), which today enforces SHARE_FILING_ACKNOWLEDGE. Not conferred by ACKNOWLEDGE. Enforcement is a separate service change'),
    ('LICENCE_DEADLINE_EVALUATE',             'LEGACY', 'HIGH',     'PROPOSED split (directive E5), not IAM-reviewed. Intended for obligations-svc POST /v1/licence-deadline-evaluations (records a certified evaluation), which today enforces OBLIGATION_CLOCK_CREATE. Not conferred by CLOCK_CREATE. Enforcement is a separate service change')
ON CONFLICT (action_name) DO NOTHING;
