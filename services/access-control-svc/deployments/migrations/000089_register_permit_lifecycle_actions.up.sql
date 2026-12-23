-- Migration 000089: actions enforced by filing-tracker-svc for the permit lifecycle (Round 2 directive Q1).
-- PERMIT_CHANGE_APPROVE is the checker step of the maker-checker change request (suspend, revoke, reinstate, variation,
-- authoritative correction); PERMIT_EVIDENCE_VERIFY is the independent review of permit evidence; PERMIT_CONFLICT_RESOLVE is
-- Legal's resolution of an AUTHORITY_CONFLICT. Registered deny-by-default: nothing is granted to any existing role, bundle
-- or principal, and the existing PERMIT_ADMINISTRATOR template is not widened, so the maker (PERMIT_UPDATE, PERMIT_STATUS_CHANGE,
-- PERMIT_TERMINATE) and the checker stay separate roles.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('PERMIT_CHANGE_APPROVE',   'LEGACY', 'HIGH', 'Enforced by filing-tracker-svc: approve or decline a permit change request (suspend, revoke, reinstate, variation, correction); the approver must differ from the requester'),
    ('PERMIT_EVIDENCE_VERIFY',  'LEGACY', 'HIGH', 'Enforced by filing-tracker-svc: independently verify or reject a permit evidence item against its digest; the verifier must differ from the person who linked it'),
    ('PERMIT_CONFLICT_RESOLVE', 'LEGACY', 'HIGH', 'Enforced by filing-tracker-svc: resolve an AUTHORITY_CONFLICT on a permit; the resolver must differ from whoever raised it and recorded its facts')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('PERMIT_CHANGE_APPROVER_ROLE',  'Permit Change Approver',  'Approve or decline permit change requests raised by others. Cannot raise them.', 'LEGAL_ENTITY', FALSE),
    ('PERMIT_EVIDENCE_VERIFIER_ROLE', 'Permit Evidence Verifier', 'Independently verify permit evidence against its digest. Cannot link evidence or change permits.', 'LEGAL_ENTITY', FALSE),
    ('PERMIT_CONFLICT_RESOLVER_ROLE', 'Permit Conflict Resolver', 'Resolve authority conflicts on permits (Legal). Cannot record the facts or change permits.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('PERMIT_CHANGE_APPROVER_ROLE',   1, ARRAY['PERMIT_CHANGE_APPROVE'],   'Initial template', 'migration:000089'),
    ('PERMIT_EVIDENCE_VERIFIER_ROLE', 1, ARRAY['PERMIT_EVIDENCE_VERIFY'],  'Initial template', 'migration:000089'),
    ('PERMIT_CONFLICT_RESOLVER_ROLE', 1, ARRAY['PERMIT_CONFLICT_RESOLVE'], 'Initial template', 'migration:000089')
ON CONFLICT (template_code, template_version) DO NOTHING;
