-- Migration 000094: split material Legal privileges (directive ZS-LEG-DEC-055 S1 / L17), plus the quarantine list read. Five actions that were
-- previously (or would otherwise be) covered by broad actions become their own deny-by-default actions:
--   REGISTER_EVIDENCE_RESTRICT             corporate-actions-svc: mark an evidence link restricted / personal data
--   CONTRACT_JURISDICTION_CERTIFY          contract-lifecycle-svc: certify a contract's jurisdiction profile
--   CONTRACT_IMPORT                        contract-lifecycle-svc: import contracts
--   CONTRACT_HISTORICAL_EVIDENCE_INTAKE    contract-lifecycle-svc: take in historical evidence
--   CONTRACT_HISTORICAL_EVIDENCE_REVIEW    contract-lifecycle-svc: review historical evidence (separate from intake)
--   OBLIGATION_DISPUTE_QUARANTINE_READ     obligation-tracking-svc: list QUARANTINED dispute cases (user-approved addition). Granted only by
--                                          version 2 of the two quarantine reconcile templates of 000093 (propose / approve).
-- Nothing is granted to any existing role, bundle or principal. The broad actions REGISTER_EVIDENCE_RECORD,
-- CONTRACT_CREATE and CONTRACT_REVIEW_DECIDE do NOT confer these. Each action has its own template; intake and review
-- are in different templates so the same template never both takes in and reviews evidence.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('REGISTER_EVIDENCE_RESTRICT',          'LEGACY', 'HIGH',     'Enforced by corporate-actions-svc: mark an evidence link as holding restricted or personal data, taking it out of every normal read. Not conferred by REGISTER_EVIDENCE_RECORD'),
    ('CONTRACT_JURISDICTION_CERTIFY',       'LEGACY', 'CRITICAL', 'Enforced by contract-lifecycle-svc: certify the jurisdiction profile of a contract. Not conferred by CONTRACT_CREATE or CONTRACT_REVIEW_DECIDE'),
    ('CONTRACT_IMPORT',                     'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: import contracts into the repository. Not conferred by CONTRACT_CREATE'),
    ('CONTRACT_HISTORICAL_EVIDENCE_INTAKE', 'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: take in historical evidence for a contract. Not conferred by CONTRACT_CREATE; does not allow reviewing it'),
    ('CONTRACT_HISTORICAL_EVIDENCE_REVIEW', 'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: review historical evidence taken in by someone else. Not conferred by CONTRACT_REVIEW_DECIDE; does not allow intake'),
    ('OBLIGATION_DISPUTE_QUARANTINE_READ', 'LEGACY', 'STANDARD', 'Enforced by obligation-tracking-svc: list QUARANTINED obligation dispute cases of a legal entity. Read only; not conferred by resolve, review or successor actions')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('REGISTER_EVIDENCE_RESTRICTOR_ROLE',    'Register Evidence Restrictor',     'Mark an evidence link as restricted or personal data. Holds nothing else.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_JURISDICTION_CERTIFIER_ROLE', 'Contract Jurisdiction Certifier',  'Certify the jurisdiction profile of a contract. Holds nothing else.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_IMPORTER_ROLE',               'Contract Importer',                'Import contracts. Holds nothing else.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_HISTORICAL_INTAKE_ROLE',      'Contract Historical Evidence Intake',  'Take in historical evidence. Cannot review it.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_HISTORICAL_REVIEWER_ROLE',    'Contract Historical Evidence Reviewer', 'Review historical evidence taken in by someone else. Cannot take it in.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('REGISTER_EVIDENCE_RESTRICTOR_ROLE',    1, ARRAY['REGISTER_EVIDENCE_RESTRICT'],          'Initial template', 'migration:000094'),
    ('CONTRACT_JURISDICTION_CERTIFIER_ROLE', 1, ARRAY['CONTRACT_JURISDICTION_CERTIFY'],       'Initial template', 'migration:000094'),
    ('CONTRACT_IMPORTER_ROLE',               1, ARRAY['CONTRACT_IMPORT'],                     'Initial template', 'migration:000094'),
    ('CONTRACT_HISTORICAL_INTAKE_ROLE',      1, ARRAY['CONTRACT_HISTORICAL_EVIDENCE_INTAKE'], 'Initial template', 'migration:000094'),
    ('CONTRACT_HISTORICAL_REVIEWER_ROLE',    1, ARRAY['CONTRACT_HISTORICAL_EVIDENCE_REVIEW'], 'Initial template', 'migration:000094'),
    ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSER_ROLE', 2, ARRAY['OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_PROPOSE','OBLIGATION_DISPUTE_QUARANTINE_READ'], 'Adds the quarantine list read', 'migration:000094'),
    ('OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVER_ROLE', 2, ARRAY['OBLIGATION_DISPUTE_QUARANTINE_RECONCILE_APPROVE','OBLIGATION_DISPUTE_QUARANTINE_READ'], 'Adds the quarantine list read', 'migration:000094')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000094'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
