-- Migration 000106: actions enforced by the governed outbox redrive (Round 2 directive Q16) in clause-template-svc,
-- contract-lifecycle-svc, filing-tracker-svc and obligation-tracking-svc (corporate-actions-svc keeps its single-row
-- requeue).
--
-- REUSED from migration 000094 (not re-registered here): OUTBOX_PARKED_READ (list quarantined events) and
-- OUTBOX_EVENT_REQUEUE (redrive ONE quarantined event, one authorized actor).
--
-- NEW, registered deny-by-default (nothing is granted to any existing role, bundle or principal):
--   OUTBOX_REDRIVE_REQUEST  request a scoped redrive; up to the service's direct limit (default 25 rows) it executes at once
--   OUTBOX_REDRIVE_APPROVE  approve (and so execute) or reject a BULK redrive; the service and a database trigger refuse the
--                           requester approving their own request
--   OUTBOX_REDRIVE_READ     read redrive requests and their outcome
-- Maker-checker is kept by giving the requesting and the approving duty their own templates; neither template holds
-- the single-row requeue or the list action, so migration 000094's rule (only OUTBOX_OPERATOR holds them) still holds.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('OUTBOX_REDRIVE_REQUEST', 'LEGACY', 'HIGH',     'Enforced by clause-template-svc, contract-lifecycle-svc, filing-tracker-svc and obligation-tracking-svc: request a scoped redrive of quarantined outbox events for a legal entity; within the direct limit it executes at once, above it it waits for a different approver'),
    ('OUTBOX_REDRIVE_APPROVE', 'LEGACY', 'CRITICAL', 'Enforced by clause-template-svc, contract-lifecycle-svc, filing-tracker-svc and obligation-tracking-svc: approve (and so execute) or reject a bulk outbox redrive; the approver must differ from the requester'),
    ('OUTBOX_REDRIVE_READ',    'LEGACY', 'STANDARD', 'Enforced by clause-template-svc, contract-lifecycle-svc, filing-tracker-svc and obligation-tracking-svc: read outbox redrive requests of a legal entity and their outcome')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('OUTBOX_REDRIVE_REQUESTER_ROLE', 'Outbox Redrive Requester', 'Request a redrive of quarantined events and read the requests. Cannot approve a bulk redrive.', 'LEGAL_ENTITY', FALSE),
    ('OUTBOX_REDRIVE_APPROVER_ROLE',  'Outbox Redrive Approver',  'Approve or reject bulk redrives requested by someone else and read the requests. Cannot request one.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('OUTBOX_REDRIVE_REQUESTER_ROLE', 1, ARRAY['OUTBOX_REDRIVE_REQUEST','OUTBOX_REDRIVE_READ'], 'Initial template', 'migration:000106'),
    ('OUTBOX_REDRIVE_APPROVER_ROLE',  1, ARRAY['OUTBOX_REDRIVE_APPROVE','OUTBOX_REDRIVE_READ'], 'Initial template', 'migration:000106')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000106'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
