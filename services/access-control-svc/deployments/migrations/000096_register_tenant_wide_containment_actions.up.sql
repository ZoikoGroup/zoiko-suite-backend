-- Migration 000096: PROPOSED tenant-wide emergency containment actions (design: LEGAL_L21_TENANT_WIDE_CONTAINMENT_DESIGN.md, section on actions).
-- A tenant-wide switch blocks every gated command class of a service for every legal entity of the tenant. Deny-by-default: nothing is
-- granted to any existing role, bundle or principal, and the per-entity CONTAINMENT_SWITCH_* actions (000091) do NOT confer any of these.
--
-- RISK TIERS BELOW ARE SUGGESTIONS ONLY. IAM has not reviewed them; IAM may re-tier any action. Who holds each duty is an IAM decision
-- and no grant is seeded here.
--   CONTAINMENT_TENANT_WIDE_REQUEST          CRITICAL (suggested)  propose / cancel a proposal
--   CONTAINMENT_TENANT_WIDE_APPROVE          CRITICAL (suggested)  engage
--   CONTAINMENT_TENANT_WIDE_REVIEW           CRITICAL (suggested)  evidence and independent review
--   CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE  CRITICAL (suggested)  independent approval of the restore
--   CONTAINMENT_TENANT_WIDE_RESTORE          CRITICAL (suggested)  execute the lift
--   CONTAINMENT_TENANT_WIDE_READ             STANDARD (suggested)  read switches and audit
-- Dual control: every duty has its own template (TENANT scope, because the switch covers the tenant, not one legal entity), and each
-- template also holds READ, as in 000091. No template holds two privileged duties.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CONTAINMENT_TENANT_WIDE_REQUEST',         'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Tenant-wide emergency containment: propose (or cancel a proposal for) a switch that blocks every gated command class of a service for the whole tenant'),
    ('CONTAINMENT_TENANT_WIDE_APPROVE',         'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Tenant-wide emergency containment: approve and engage a proposed tenant-wide switch; the approver must differ from the requester'),
    ('CONTAINMENT_TENANT_WIDE_REVIEW',          'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Tenant-wide emergency containment: record the evidence and independent review that precede a restore'),
    ('CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE', 'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Tenant-wide emergency containment: independently approve the restore of an engaged tenant-wide switch'),
    ('CONTAINMENT_TENANT_WIDE_RESTORE',         'LEGACY', 'CRITICAL', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Tenant-wide emergency containment: lift an engaged tenant-wide switch after evidence, review and restore approval'),
    ('CONTAINMENT_TENANT_WIDE_READ',            'LEGACY', 'STANDARD', 'PROPOSED, not IAM-reviewed (tier is a suggestion). Tenant-wide emergency containment: read tenant-wide switches and their audit trail')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('CONTAINMENT_TENANT_WIDE_REQUESTER_ROLE',        'Tenant-wide Containment Requester',        'Propose tenant-wide containment switches and read them. Cannot approve, review, approve a restore or restore.', 'TENANT', FALSE),
    ('CONTAINMENT_TENANT_WIDE_APPROVER_ROLE',         'Tenant-wide Containment Approver',         'Approve and engage proposed tenant-wide containment switches. Cannot request, review, approve a restore or restore.', 'TENANT', FALSE),
    ('CONTAINMENT_TENANT_WIDE_REVIEWER_ROLE',         'Tenant-wide Containment Reviewer',         'Give the independent review that precedes a tenant-wide restore. Cannot request, approve, approve a restore or restore.', 'TENANT', FALSE),
    ('CONTAINMENT_TENANT_WIDE_RESTORE_APPROVER_ROLE', 'Tenant-wide Containment Restore Approver', 'Independently approve the restore of a tenant-wide containment switch. Cannot request, approve, review or restore.', 'TENANT', FALSE),
    ('CONTAINMENT_TENANT_WIDE_RESTORER_ROLE',         'Tenant-wide Containment Restorer',         'Lift an engaged tenant-wide containment switch once evidence, review and restore approval are on record. Cannot request, approve, review or approve a restore.', 'TENANT', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('CONTAINMENT_TENANT_WIDE_REQUESTER_ROLE',        1, ARRAY['CONTAINMENT_TENANT_WIDE_REQUEST','CONTAINMENT_TENANT_WIDE_READ'],         'Initial template', 'migration:000096'),
    ('CONTAINMENT_TENANT_WIDE_APPROVER_ROLE',         1, ARRAY['CONTAINMENT_TENANT_WIDE_APPROVE','CONTAINMENT_TENANT_WIDE_READ'],         'Initial template', 'migration:000096'),
    ('CONTAINMENT_TENANT_WIDE_REVIEWER_ROLE',         1, ARRAY['CONTAINMENT_TENANT_WIDE_REVIEW','CONTAINMENT_TENANT_WIDE_READ'],          'Initial template', 'migration:000096'),
    ('CONTAINMENT_TENANT_WIDE_RESTORE_APPROVER_ROLE', 1, ARRAY['CONTAINMENT_TENANT_WIDE_RESTORE_APPROVE','CONTAINMENT_TENANT_WIDE_READ'], 'Initial template', 'migration:000096'),
    ('CONTAINMENT_TENANT_WIDE_RESTORER_ROLE',         1, ARRAY['CONTAINMENT_TENANT_WIDE_RESTORE','CONTAINMENT_TENANT_WIDE_READ'],         'Initial template', 'migration:000096')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000096'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
