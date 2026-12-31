-- Migration 000107: actions enforced by obligation-tracking-svc for the supervised reconciliation of QUARANTINED dispute
-- cases (Round 2 directive Q8, "correct through authorized, versioned successor remedy or supervised reconciliation";
-- obligation-tracking migration 000012). Reconciliation is maker-checker: one principal PROPOSES the correct state/outcome
-- mapping, a different, independent principal APPROVES (or rejects) it. The two are separate actions with separate role
-- templates, so no template - and no role instantiated from one - can both propose and approve. Registered deny-by-default:
-- nothing is granted to any existing role, bundle or principal. Independence of the approver from the proposer and from
-- the principal who raised the case is enforced by the service and the database, not by this registry. Neither is the
-- resolve, review or successor action: the right to decide a case is not the right to reconcile a quarantined one.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSE', 'LEGACY', 'HIGH', 'Enforced by obligation-tracking-svc: propose the correct state/outcome mapping for a QUARANTINED obligation dispute case; changes nothing until a different principal approves'),
    ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE', 'LEGACY', 'HIGH', 'Enforced by obligation-tracking-svc: approve or reject a proposed reconciliation of a QUARANTINED obligation dispute case; the approver must differ from the proposer and from the principal who raised the case')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSER_ROLE', 'Obligation Dispute Quarantine Reconciliation Proposer', 'Propose the correct mapping for a quarantined dispute case. Cannot approve a reconciliation, and cannot raise, review or resolve disputes.', 'LEGAL_ENTITY', FALSE),
    ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVER_ROLE', 'Obligation Dispute Quarantine Reconciliation Approver', 'Approve or reject a proposed reconciliation of a quarantined dispute case. Cannot propose one, and cannot raise, review or resolve disputes.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSER_ROLE', 1, ARRAY['OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSE'], 'Initial template', 'migration:000107'),
    ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVER_ROLE', 1, ARRAY['OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE'], 'Initial template', 'migration:000107')
ON CONFLICT (template_code, template_version) DO NOTHING;
