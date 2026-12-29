-- Migration 000105: actions enforced by board-resolutions-svc and contract-lifecycle-svc for scoped emergency containment
-- switches (Round 2 directive Q13). A containment switch only BLOCKS a command class (voting initiation / vote casting,
-- signature dispatch / execution certification) for one legal entity; it never relaxes a gate. Registered deny-by-default:
-- nothing is granted to any existing role, bundle or principal. Dual control is kept by giving every duty its own
-- template: REQUESTER proposes, APPROVER engages, REVIEWER gives the independent review, RESTORER lifts. The services also
-- refuse the same actor in two of those duties on one switch.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CONTAINMENT_SWITCH_REQUEST', 'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc and contract-lifecycle-svc: propose (or cancel a proposal for) an emergency containment switch that blocks one command class for one legal entity'),
    ('CONTAINMENT_SWITCH_APPROVE', 'LEGACY', 'CRITICAL', 'Enforced by board-resolutions-svc and contract-lifecycle-svc: approve and engage a proposed containment switch; the approver must differ from the requester'),
    ('CONTAINMENT_SWITCH_REVIEW',  'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc and contract-lifecycle-svc: record the independent review and evidence that precede lifting a containment switch'),
    ('CONTAINMENT_SWITCH_RESTORE', 'LEGACY', 'CRITICAL', 'Enforced by board-resolutions-svc and contract-lifecycle-svc: lift an engaged containment switch after evidence, independent review and backlog reconciliation; the restorer must differ from the requester, approver and reviewer'),
    ('CONTAINMENT_SWITCH_READ',    'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc and contract-lifecycle-svc: read containment switches and their audit trail for a legal entity')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('CONTAINMENT_SWITCH_REQUESTER_ROLE', 'Containment Switch Requester', 'Propose containment switches and read them. Cannot approve, review or restore.', 'LEGAL_ENTITY', FALSE),
    ('CONTAINMENT_SWITCH_APPROVER_ROLE',  'Containment Switch Approver',  'Approve and engage proposed containment switches. Cannot request, review or restore.', 'LEGAL_ENTITY', FALSE),
    ('CONTAINMENT_SWITCH_REVIEWER_ROLE',  'Containment Switch Reviewer',  'Give the independent review that precedes a restore. Cannot request, approve or restore.', 'LEGAL_ENTITY', FALSE),
    ('CONTAINMENT_SWITCH_RESTORER_ROLE',  'Containment Switch Restorer',  'Lift an engaged containment switch once evidence, review and reconciliation are on record. Cannot request, approve or review.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('CONTAINMENT_SWITCH_REQUESTER_ROLE', 1, ARRAY['CONTAINMENT_SWITCH_REQUEST','CONTAINMENT_SWITCH_READ'], 'Initial template', 'migration:000105'),
    ('CONTAINMENT_SWITCH_APPROVER_ROLE',  1, ARRAY['CONTAINMENT_SWITCH_APPROVE','CONTAINMENT_SWITCH_READ'], 'Initial template', 'migration:000105'),
    ('CONTAINMENT_SWITCH_REVIEWER_ROLE',  1, ARRAY['CONTAINMENT_SWITCH_REVIEW','CONTAINMENT_SWITCH_READ'], 'Initial template', 'migration:000105'),
    ('CONTAINMENT_SWITCH_RESTORER_ROLE',  1, ARRAY['CONTAINMENT_SWITCH_RESTORE','CONTAINMENT_SWITCH_READ'], 'Initial template', 'migration:000105')
ON CONFLICT (template_code, template_version) DO NOTHING;
