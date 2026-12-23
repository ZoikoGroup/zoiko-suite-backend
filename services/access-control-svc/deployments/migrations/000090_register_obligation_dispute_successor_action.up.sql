-- Migration 000090: action enforced by obligation-tracking-svc for correcting a finalised obligation dispute decision
-- (Round 2 directive Q8). A finalised decision is never edited; a correction is a new, versioned successor decision recorded
-- by this separate command, so the right to resolve a case (OBLIGATION_DISPUTE_RESOLVE) is not the right to rewrite a
-- decision. Registered deny-by-default: nothing is granted to any existing role, bundle or principal. The adjudicator must
-- also differ from the principal who raised the case; the service and the database enforce that, not this registry.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('OBLIGATION_DISPUTE_SUCCESSOR_RECORD', 'LEGACY', 'HIGH', 'Enforced by obligation-tracking-svc: record a versioned successor decision that corrects a finalised obligation dispute decision; the adjudicator must differ from the principal who raised the case')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('OBLIGATION_DISPUTE_SUCCESSOR_ADJUDICATOR_ROLE', 'Obligation Dispute Successor Adjudicator', 'Record a successor decision that corrects a finalised obligation dispute decision. Cannot raise, review or resolve disputes.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('OBLIGATION_DISPUTE_SUCCESSOR_ADJUDICATOR_ROLE', 1, ARRAY['OBLIGATION_DISPUTE_SUCCESSOR_RECORD'], 'Initial template', 'migration:000090')
ON CONFLICT (template_code, template_version) DO NOTHING;
