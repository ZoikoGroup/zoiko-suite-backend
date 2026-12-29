-- Migration 000091: role templates for the Legal / Corporate registers (LEG-02, 03, 09, 10, 11, 12).
--
-- Migrations 000086-000090 registered the actions the register services enforce but deliberately created no role
-- template, so no role could hold them and every write was refused. These templates make the actions grantable.
--
-- Separation of duties is built into the split, not left to the tenant:
--   * proposing a share transaction or an officer appointment (CORPORATE_SECRETARY) and approving or effecting it
--     (CORPORATE_REGISTER_APPROVER) are different templates, so a single role cannot do both. The services also
--     refuse self-approval per object; this keeps the static grant consistent with that rule.
--   * removing an officer (HIGH risk) sits with the approver, not the secretary.
--   * classifying or reopening a matter and disposing of an IP asset (HIGH risk) sit with LEGAL_MATTER_MANAGER only.
--
-- These are starting points: a tenant instantiates them as roles and may narrow them. They are versioned and
-- append-only like every template (000009).

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('LEGAL_REGISTER_READER',       'Legal Register Reader',
     'Read the share, officer, legal matter, IP, permit registers and the obligation calendar. No write access.', 'LEGAL_ENTITY', FALSE),
    ('CORPORATE_SECRETARY',         'Corporate Secretary',
     'Prepare corporate register changes: create share classes, propose share transactions and officer appointments, record resignations and filings. Cannot approve or effect them.', 'LEGAL_ENTITY', FALSE),
    ('CORPORATE_REGISTER_APPROVER', 'Corporate Register Approver',
     'Approve and effect share transactions, approve officer appointments, remove officers and certify ownership snapshots. Cannot propose them.', 'LEGAL_ENTITY', FALSE),
    ('LEGAL_MATTER_MANAGER',        'Legal Matter and IP Manager',
     'Run legal matters (open, counsel, deadlines, classify, hold request, close, reopen) and the IP register.', 'LEGAL_ENTITY', FALSE),
    ('PERMIT_ADMINISTRATOR',        'Permit and Licence Administrator',
     'Maintain the permits and licences register: create, update conditions and renewals, change status, terminate.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('LEGAL_REGISTER_READER', 1,
     ARRAY['SHARE_REGISTER_READ','OFFICER_REGISTER_READ','LEGAL_MATTER_READ','IP_ASSET_READ','PERMIT_READ','OBLIGATION_READ'],
     'Initial read-only template for the legal registers', 'migration:000091'),
    ('CORPORATE_SECRETARY', 1,
     ARRAY['SHARE_CLASS_CREATE','SHARE_TRANSACTION_PROPOSE','SHARE_TRANSACTION_REGISTER',
           'OFFICER_APPOINTMENT_PROPOSE','OFFICER_APPOINTMENT_RECORD','OFFICER_RESIGNATION_RECORD','OFFICER_FILING_RECORD',
           'SHARE_REGISTER_READ','OFFICER_REGISTER_READ'],
     'Initial preparer template for the share and officer registers', 'migration:000091'),
    ('CORPORATE_REGISTER_APPROVER', 1,
     ARRAY['SHARE_TRANSACTION_APPROVE','SHARE_TRANSACTION_EFFECT','OFFICER_APPOINTMENT_APPROVE','OFFICER_REMOVE',
           'OWNERSHIP_SNAPSHOT_CERTIFY','SHARE_REGISTER_READ','OFFICER_REGISTER_READ'],
     'Initial approver template for the share and officer registers', 'migration:000091'),
    ('LEGAL_MATTER_MANAGER', 1,
     ARRAY['LEGAL_MATTER_OPEN','LEGAL_MATTER_UPDATE','LEGAL_MATTER_CLASSIFY','LEGAL_MATTER_HOLD_REQUEST',
           'LEGAL_MATTER_CLOSE','LEGAL_MATTER_REOPEN','LEGAL_MATTER_READ',
           'IP_ASSET_CREATE','IP_ASSET_UPDATE','IP_ASSET_DISPOSE','IP_ASSET_READ'],
     'Initial template for legal matters and the IP register', 'migration:000091'),
    ('PERMIT_ADMINISTRATOR', 1,
     ARRAY['PERMIT_CREATE','PERMIT_UPDATE','PERMIT_STATUS_CHANGE','PERMIT_TERMINATE','PERMIT_READ'],
     'Initial template for the permits and licences register', 'migration:000091')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000091'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
