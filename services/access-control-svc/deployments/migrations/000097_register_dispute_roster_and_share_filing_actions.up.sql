-- Migration 000097: actions obligation-tracking-svc (obligation disputes), board-resolutions-svc (voter roster sync) and
-- corporate-actions-svc (register evidence and share filings) enforce and that were never registered, so no bundle could
-- grant them and every route behind them refused everyone.
--
-- Separation of duties is kept by giving each duty its own template, so a tenant can assign them to different people:
--   * disputes: the raiser raises and withdraws; the reviewer reviews, escalates and resolves. No template holds both
--     OBLIGATION_DISPUTE_RAISE and OBLIGATION_DISPUTE_RESOLVE.
--   * share filings: the clerk records a filing; the acknowledger acknowledges it. No template holds both
--     SHARE_FILING_RECORD and SHARE_FILING_ACKNOWLEDGE.
--   * RESOLUTION_ADMINISTRATOR v2 gains RESOLUTION_ROSTER_SYNC (it prepares the resolution; the authoriser does not).
--   * CORPORATE_SECRETARY v4 gains REGISTER_EVIDENCE_RECORD (it already holds the register read actions).

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('OBLIGATION_DISPUTE_RAISE',    'LEGACY', 'STANDARD', 'Enforced by obligation-tracking-svc: raise a dispute against an obligation'),
    ('OBLIGATION_DISPUTE_REVIEW',   'LEGACY', 'STANDARD', 'Enforced by obligation-tracking-svc: take an obligation dispute under review'),
    ('OBLIGATION_DISPUTE_ESCALATE', 'LEGACY', 'HIGH',     'Enforced by obligation-tracking-svc: escalate an obligation dispute; a reason is required'),
    ('OBLIGATION_DISPUTE_RESOLVE',  'LEGACY', 'HIGH',     'Enforced by obligation-tracking-svc: resolve an obligation dispute; a resolution is required'),
    ('OBLIGATION_DISPUTE_WITHDRAW', 'LEGACY', 'STANDARD', 'Enforced by obligation-tracking-svc: withdraw an obligation dispute; a reason is required'),
    ('RESOLUTION_ROSTER_SYNC',      'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: read the registers into a resolution''s voter roster snapshots, and read them back'),
    ('REGISTER_EVIDENCE_RECORD',    'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: attach evidence to a share class, share transaction, officer or beneficial owner'),
    ('SHARE_FILING_RECORD',         'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: record a share filing made with a registry'),
    ('SHARE_FILING_ACKNOWLEDGE',    'LEGACY', 'HIGH',     'Enforced by corporate-actions-svc: acknowledge a recorded share filing; kept apart from recording it')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('OBLIGATION_DISPUTE_RAISER', 'Obligation Dispute Raiser',
     'Raise a dispute against an obligation and withdraw it. Cannot review, escalate or resolve.', 'LEGAL_ENTITY', FALSE),
    ('OBLIGATION_DISPUTE_REVIEWER', 'Obligation Dispute Reviewer',
     'Review, escalate and resolve obligation disputes. Cannot raise or withdraw them.', 'LEGAL_ENTITY', FALSE),
    ('SHARE_FILING_CLERK', 'Share Filing Clerk',
     'Record share filings made with a registry. Cannot acknowledge them.', 'LEGAL_ENTITY', FALSE),
    ('SHARE_FILING_ACKNOWLEDGER', 'Share Filing Acknowledger',
     'Acknowledge recorded share filings. Cannot record them.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('RESOLUTION_ADMINISTRATOR', 2,
     ARRAY['RESOLUTION_PROPOSE','RESOLUTION_AMEND_TEXT','RESOLUTION_ROSTER_SYNC'],
     'Adds syncing the voter roster from the registers', 'migration:000097'),
    ('CORPORATE_SECRETARY', 4,
     ARRAY['SHARE_CLASS_CREATE','SHARE_TRANSACTION_PROPOSE','SHARE_TRANSACTION_REGISTER',
           'OFFICER_APPOINTMENT_PROPOSE','OFFICER_APPOINTMENT_RECORD','OFFICER_RESIGNATION_RECORD','OFFICER_FILING_RECORD',
           'SHARE_REGISTER_READ','OFFICER_REGISTER_READ',
           'BENEFICIAL_OWNER_DECLARE','BENEFICIAL_OWNER_CEASE','BENEFICIAL_OWNER_READ',
           'MEETING_START','MEETING_ADJOURN','MEETING_RESUME','MEETING_COMPLETE',
           'CORPORATE_RECORD_CREATE','CORPORATE_RECORD_FILE','CORPORATE_RECORD_READ',
           'REGISTER_EVIDENCE_RECORD'],
     'Adds attaching evidence to register entries', 'migration:000097'),
    ('OBLIGATION_DISPUTE_RAISER', 1,
     ARRAY['OBLIGATION_DISPUTE_RAISE','OBLIGATION_DISPUTE_WITHDRAW'],
     'Initial template', 'migration:000097'),
    ('OBLIGATION_DISPUTE_REVIEWER', 1,
     ARRAY['OBLIGATION_DISPUTE_REVIEW','OBLIGATION_DISPUTE_ESCALATE','OBLIGATION_DISPUTE_RESOLVE'],
     'Initial template', 'migration:000097'),
    ('SHARE_FILING_CLERK', 1, ARRAY['SHARE_FILING_RECORD'], 'Initial template', 'migration:000097'),
    ('SHARE_FILING_ACKNOWLEDGER', 1, ARRAY['SHARE_FILING_ACKNOWLEDGE'], 'Initial template', 'migration:000097')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000097'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
