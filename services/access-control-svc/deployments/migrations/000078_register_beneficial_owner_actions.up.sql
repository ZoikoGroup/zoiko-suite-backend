-- Migration 000078: actions corporate-actions-svc enforces for LEG-03 beneficial-owner declarations, and version 2
-- of the three role templates from 000077 that gain them.
--
-- Separation of duties: the secretary declares, the approver confirms with evidence (the service also refuses the
-- declarer confirming their own declaration), and either may cease a declaration. Read goes to the reader.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('BENEFICIAL_OWNER_DECLARE', 'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: declare a beneficial owner of a legal entity'),
    ('BENEFICIAL_OWNER_CONFIRM', 'LEGACY', 'HIGH',     'Enforced by corporate-actions-svc: confirm a beneficial owner declaration against evidence'),
    ('BENEFICIAL_OWNER_CEASE',   'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: cease a beneficial owner declaration'),
    ('BENEFICIAL_OWNER_READ',    'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: read beneficial owner declarations and the review against the cap table')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('LEGAL_REGISTER_READER', 2,
     ARRAY['SHARE_REGISTER_READ','OFFICER_REGISTER_READ','LEGAL_MATTER_READ','IP_ASSET_READ','PERMIT_READ','OBLIGATION_READ',
           'BENEFICIAL_OWNER_READ'],
     'Adds reading beneficial owner declarations', 'migration:000078'),
    ('CORPORATE_SECRETARY', 2,
     ARRAY['SHARE_CLASS_CREATE','SHARE_TRANSACTION_PROPOSE','SHARE_TRANSACTION_REGISTER',
           'OFFICER_APPOINTMENT_PROPOSE','OFFICER_APPOINTMENT_RECORD','OFFICER_RESIGNATION_RECORD','OFFICER_FILING_RECORD',
           'SHARE_REGISTER_READ','OFFICER_REGISTER_READ',
           'BENEFICIAL_OWNER_DECLARE','BENEFICIAL_OWNER_CEASE','BENEFICIAL_OWNER_READ'],
     'Adds declaring and ceasing beneficial owner declarations', 'migration:000078'),
    ('CORPORATE_REGISTER_APPROVER', 2,
     ARRAY['SHARE_TRANSACTION_APPROVE','SHARE_TRANSACTION_EFFECT','OFFICER_APPOINTMENT_APPROVE','OFFICER_REMOVE',
           'OWNERSHIP_SNAPSHOT_CERTIFY','SHARE_REGISTER_READ','OFFICER_REGISTER_READ',
           'BENEFICIAL_OWNER_CONFIRM','BENEFICIAL_OWNER_CEASE','BENEFICIAL_OWNER_READ'],
     'Adds confirming beneficial owner declarations', 'migration:000078')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000078'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
