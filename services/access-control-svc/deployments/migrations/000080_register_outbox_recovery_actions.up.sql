-- Migration 000080: actions corporate-actions-svc enforces for parked outbox events, and the template that grants them.
--
-- After ten failed deliveries the service's outbox relay parks an event. Listing parked events and putting one back
-- are operator actions, deliberately not part of CORPORATE_SECRETARY or CORPORATE_REGISTER_APPROVER: whoever prepares
-- or decides on a register change should not also be the one re-sending its events. Requeueing is HIGH risk (it
-- re-publishes a committed fact) and the service requires a reason and records every requeue append-only.
--
-- A tenant instantiates the template as a role on the legal entities whose events the operator may recover.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('OUTBOX_PARKED_READ',   'LEGACY', 'STANDARD', 'Enforced by corporate-actions-svc: list the outbox events of a legal entity that failed delivery and were parked'),
    ('OUTBOX_EVENT_REQUEUE', 'LEGACY', 'HIGH',     'Enforced by corporate-actions-svc: put a parked outbox event back in the relay queue; a reason is required and the requeue is recorded')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('OUTBOX_OPERATOR', 'Event Delivery Operator',
     'See the events of a legal entity that could not be delivered and put them back in the queue once the cause is fixed. Cannot change any register.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('OUTBOX_OPERATOR', 1,
     ARRAY['OUTBOX_PARKED_READ','OUTBOX_EVENT_REQUEUE'],
     'Initial template for recovering parked outbox events', 'migration:000080')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000080'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
