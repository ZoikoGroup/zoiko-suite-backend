-- Migration 000079: actions board-resolutions-svc enforces for meeting transitions (LEG-04) and corporate-actions-svc
-- enforces for the corporate record (LEG-01), and version 3 of the three role templates from 000077/000078 that gain them.
--
-- Separation of duties, consistent with 000077:
--   * the secretary prepares: runs a meeting (start, adjourn, resume, complete) and creates and files corporate records.
--   * the approver decides: cancels a meeting (HIGH), approves, makes effective and withdraws a corporate record (HIGH).
--     The service also refuses the maker approving or effecting their own record; this keeps the static grant consistent.
--   * read goes to the reader, the secretary and the approver.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('MEETING_START',    'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: open a scheduled meeting'),
    ('MEETING_ADJOURN',  'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: adjourn a meeting in progress'),
    ('MEETING_RESUME',   'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: resume an adjourned meeting'),
    ('MEETING_CANCEL',   'LEGACY', 'HIGH',     'Enforced by board-resolutions-svc: cancel a meeting that has not been completed; a reason is required'),
    ('MEETING_COMPLETE', 'LEGACY', 'STANDARD', 'Enforced by board-resolutions-svc: complete a meeting in progress'),
    ('CORPORATE_RECORD_CREATE',   'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: record a corporate record (registry particulars, constitutional document, certificate, filing artifact or record-book entry) with its evidence'),
    ('CORPORATE_RECORD_READ',     'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: read the record book, an as-of record, a record and its filing history'),
    ('CORPORATE_RECORD_APPROVE',  'LEGACY', 'HIGH',     'Enforced by corporate-actions-svc: approve a corporate record; never by the principal who made it'),
    ('CORPORATE_RECORD_FILE',     'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: record a registry filing and the registry''s answer'),
    ('CORPORATE_RECORD_EFFECT',   'LEGACY', 'HIGH',     'Enforced by corporate-actions-svc: make a corporate record effective or supersede it'),
    ('CORPORATE_RECORD_WITHDRAW', 'LEGACY', 'HIGH',     'Enforced by corporate-actions-svc: withdraw or archive a corporate record')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('LEGAL_REGISTER_READER', 3,
     ARRAY['SHARE_REGISTER_READ','OFFICER_REGISTER_READ','LEGAL_MATTER_READ','IP_ASSET_READ','PERMIT_READ','OBLIGATION_READ',
           'BENEFICIAL_OWNER_READ',
           'CORPORATE_RECORD_READ'],
     'Adds reading the corporate record', 'migration:000079'),
    ('CORPORATE_SECRETARY', 3,
     ARRAY['SHARE_CLASS_CREATE','SHARE_TRANSACTION_PROPOSE','SHARE_TRANSACTION_REGISTER',
           'OFFICER_APPOINTMENT_PROPOSE','OFFICER_APPOINTMENT_RECORD','OFFICER_RESIGNATION_RECORD','OFFICER_FILING_RECORD',
           'SHARE_REGISTER_READ','OFFICER_REGISTER_READ',
           'BENEFICIAL_OWNER_DECLARE','BENEFICIAL_OWNER_CEASE','BENEFICIAL_OWNER_READ',
           'MEETING_START','MEETING_ADJOURN','MEETING_RESUME','MEETING_COMPLETE',
           'CORPORATE_RECORD_CREATE','CORPORATE_RECORD_FILE','CORPORATE_RECORD_READ'],
     'Adds running meetings and creating and filing corporate records', 'migration:000079'),
    ('CORPORATE_REGISTER_APPROVER', 3,
     ARRAY['SHARE_TRANSACTION_APPROVE','SHARE_TRANSACTION_EFFECT','OFFICER_APPOINTMENT_APPROVE','OFFICER_REMOVE',
           'OWNERSHIP_SNAPSHOT_CERTIFY','SHARE_REGISTER_READ','OFFICER_REGISTER_READ',
           'BENEFICIAL_OWNER_CONFIRM','BENEFICIAL_OWNER_CEASE','BENEFICIAL_OWNER_READ',
           'MEETING_CANCEL',
           'CORPORATE_RECORD_APPROVE','CORPORATE_RECORD_EFFECT','CORPORATE_RECORD_WITHDRAW','CORPORATE_RECORD_READ'],
     'Adds cancelling meetings and approving, effecting and withdrawing corporate records', 'migration:000079')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000079'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
