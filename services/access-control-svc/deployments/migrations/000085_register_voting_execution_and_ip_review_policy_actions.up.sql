-- Migration 000085: actions enforced by board-resolutions-svc (voting policies, identity bindings, proxies, restarts,
-- external adoption), contract-lifecycle-svc (execution policies and external execution evidence, IP review cadence
-- policies) that were never registered, so no bundle could grant them and every route behind them refused everyone.
-- Registered deny-by-default: nothing is granted to any existing role, bundle or principal.
--
-- Maker-checker is kept by giving each duty its own template; no template holds both sides of a pair:
--   voting policy: AUTHOR (create) vs APPROVER (approve, retire)
--   identity binding: RECORDER (record, read) vs VERIFIER (verify, revoke, read)
--   proxy: RECORDER vs VERIFIER
--   external adoption: RECORDER vs VERIFIER
--   execution policy: AUTHOR vs APPROVER (approve, retire)
--   execution evidence: SUBMITTER vs REVIEWER
--   IP review policy: AUTHOR vs APPROVER (approve, retire, backfill)

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('VOTING_POLICY_CREATE',               'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: draft a voting policy'),
    ('VOTING_POLICY_APPROVE',              'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: approve a voting policy; the approver must differ from the author'),
    ('VOTING_POLICY_RETIRE',               'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: retire a voting policy'),
    ('IDENTITY_BINDING_RECORD',            'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: record an unverified binding of a holder to a principal'),
    ('IDENTITY_BINDING_VERIFY',            'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: verify an identity binding; neither the recorder nor the bound principal'),
    ('IDENTITY_BINDING_REVOKE',            'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: revoke an identity binding'),
    ('IDENTITY_BINDING_READ',              'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: read identity bindings'),
    ('RESOLUTION_PROXY_RECORD',            'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: record a proxy delegation for a resolution'),
    ('RESOLUTION_PROXY_VERIFY',            'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: verify a proxy delegation; kept apart from recording it'),
    ('RESOLUTION_RESTART_VOTING',          'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: restart voting under a controlled restart'),
    ('RESOLUTION_EXTERNAL_ADOPTION_RECORD','LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: record a resolution adopted outside the platform'),
    ('RESOLUTION_EXTERNAL_ADOPTION_VERIFY','LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: verify an external adoption; kept apart from recording it'),
    ('CONTRACT_EXECUTION_POLICY_AUTHOR',   'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: draft an execution policy'),
    ('CONTRACT_EXECUTION_POLICY_APPROVE',  'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: approve an execution policy; the approver must differ from the author'),
    ('CONTRACT_EXECUTION_POLICY_RETIRE',   'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: retire an execution policy'),
    ('CONTRACT_EXECUTION_EVIDENCE_SUBMIT', 'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: submit external execution evidence'),
    ('CONTRACT_EXECUTION_EVIDENCE_REVIEW', 'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: review external execution evidence; a different person from the submitter and signatories'),
    ('IP_REVIEW_POLICY_AUTHOR',            'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: draft an IP review cadence policy'),
    ('IP_REVIEW_POLICY_APPROVE',           'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: approve an IP review cadence policy; the approver must differ from the author'),
    ('IP_REVIEW_POLICY_RETIRE',            'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: retire an IP review cadence policy'),
    ('IP_REVIEW_POLICY_BACKFILL',          'LEGACY', 'HIGH',     'Enforced by contract-lifecycle-svc: backfill IP review schedules under an approved policy')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('VOTING_POLICY_AUTHOR',        'Voting Policy Author',        'Draft voting policies. Cannot approve or retire them.', 'LEGAL_ENTITY', FALSE),
    ('VOTING_POLICY_APPROVER',      'Voting Policy Approver',      'Approve and retire voting policies. Cannot draft them.', 'LEGAL_ENTITY', FALSE),
    ('IDENTITY_BINDING_RECORDER',   'Identity Binding Recorder',   'Record identity bindings and read them. Cannot verify or revoke them.', 'LEGAL_ENTITY', FALSE),
    ('IDENTITY_BINDING_VERIFIER',   'Identity Binding Verifier',   'Verify and revoke identity bindings and read them. Cannot record them.', 'LEGAL_ENTITY', FALSE),
    ('RESOLUTION_PROXY_RECORDER',   'Resolution Proxy Recorder',   'Record proxy delegations. Cannot verify them.', 'LEGAL_ENTITY', FALSE),
    ('RESOLUTION_PROXY_VERIFIER',   'Resolution Proxy Verifier',   'Verify proxy delegations. Cannot record them.', 'LEGAL_ENTITY', FALSE),
    ('RESOLUTION_VOTING_RESTARTER', 'Resolution Voting Restarter', 'Restart voting under a controlled restart.', 'LEGAL_ENTITY', FALSE),
    ('RESOLUTION_EXTERNAL_ADOPTION_RECORDER', 'External Adoption Recorder', 'Record resolutions adopted outside the platform. Cannot verify them.', 'LEGAL_ENTITY', FALSE),
    ('RESOLUTION_EXTERNAL_ADOPTION_VERIFIER', 'External Adoption Verifier', 'Verify external adoptions. Cannot record them.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_EXECUTION_POLICY_AUTHOR_ROLE',   'Execution Policy Author',   'Draft contract execution policies. Cannot approve or retire them.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_EXECUTION_POLICY_APPROVER_ROLE', 'Execution Policy Approver', 'Approve and retire contract execution policies. Cannot draft them.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_EXECUTION_EVIDENCE_SUBMITTER',   'Execution Evidence Submitter', 'Submit external execution evidence. Cannot review it.', 'LEGAL_ENTITY', FALSE),
    ('CONTRACT_EXECUTION_EVIDENCE_REVIEWER',    'Execution Evidence Reviewer',  'Review external execution evidence. Cannot submit it.', 'LEGAL_ENTITY', FALSE),
    ('IP_REVIEW_POLICY_AUTHOR_ROLE',   'IP Review Policy Author',   'Draft IP review cadence policies. Cannot approve, retire or backfill them.', 'LEGAL_ENTITY', FALSE),
    ('IP_REVIEW_POLICY_APPROVER_ROLE', 'IP Review Policy Approver', 'Approve, retire and backfill IP review cadence policies. Cannot draft them.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('VOTING_POLICY_AUTHOR', 1, ARRAY['VOTING_POLICY_CREATE'], 'Initial template', 'migration:000085'),
    ('VOTING_POLICY_APPROVER', 1, ARRAY['VOTING_POLICY_APPROVE','VOTING_POLICY_RETIRE'], 'Initial template', 'migration:000085'),
    ('IDENTITY_BINDING_RECORDER', 1, ARRAY['IDENTITY_BINDING_RECORD','IDENTITY_BINDING_READ'], 'Initial template', 'migration:000085'),
    ('IDENTITY_BINDING_VERIFIER', 1, ARRAY['IDENTITY_BINDING_VERIFY','IDENTITY_BINDING_REVOKE','IDENTITY_BINDING_READ'], 'Initial template', 'migration:000085'),
    ('RESOLUTION_PROXY_RECORDER', 1, ARRAY['RESOLUTION_PROXY_RECORD'], 'Initial template', 'migration:000085'),
    ('RESOLUTION_PROXY_VERIFIER', 1, ARRAY['RESOLUTION_PROXY_VERIFY'], 'Initial template', 'migration:000085'),
    ('RESOLUTION_VOTING_RESTARTER', 1, ARRAY['RESOLUTION_RESTART_VOTING'], 'Initial template', 'migration:000085'),
    ('RESOLUTION_EXTERNAL_ADOPTION_RECORDER', 1, ARRAY['RESOLUTION_EXTERNAL_ADOPTION_RECORD'], 'Initial template', 'migration:000085'),
    ('RESOLUTION_EXTERNAL_ADOPTION_VERIFIER', 1, ARRAY['RESOLUTION_EXTERNAL_ADOPTION_VERIFY'], 'Initial template', 'migration:000085'),
    ('CONTRACT_EXECUTION_POLICY_AUTHOR_ROLE', 1, ARRAY['CONTRACT_EXECUTION_POLICY_AUTHOR'], 'Initial template', 'migration:000085'),
    ('CONTRACT_EXECUTION_POLICY_APPROVER_ROLE', 1, ARRAY['CONTRACT_EXECUTION_POLICY_APPROVE','CONTRACT_EXECUTION_POLICY_RETIRE'], 'Initial template', 'migration:000085'),
    ('CONTRACT_EXECUTION_EVIDENCE_SUBMITTER', 1, ARRAY['CONTRACT_EXECUTION_EVIDENCE_SUBMIT'], 'Initial template', 'migration:000085'),
    ('CONTRACT_EXECUTION_EVIDENCE_REVIEWER', 1, ARRAY['CONTRACT_EXECUTION_EVIDENCE_REVIEW'], 'Initial template', 'migration:000085'),
    ('IP_REVIEW_POLICY_AUTHOR_ROLE', 1, ARRAY['IP_REVIEW_POLICY_AUTHOR'], 'Initial template', 'migration:000085'),
    ('IP_REVIEW_POLICY_APPROVER_ROLE', 1, ARRAY['IP_REVIEW_POLICY_APPROVE','IP_REVIEW_POLICY_RETIRE','IP_REVIEW_POLICY_BACKFILL'], 'Initial template', 'migration:000085')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000085'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
