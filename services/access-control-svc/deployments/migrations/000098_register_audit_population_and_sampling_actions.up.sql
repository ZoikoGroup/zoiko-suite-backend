-- Migration 000098: the five actions evidence-manifest-svc enforces for audit populations and sampling
-- (AUDIT_POPULATION_WRITE/READ, SAMPLE_DESIGN_WRITE/READ, SAMPLE_EXECUTE) and that were never registered, so no bundle
-- could grant them and every route behind them refused everyone. Directive Q14: registered deny-by-default, with distinct
-- read / write / execute scopes. Nothing here is granted to any existing role, bundle or principal.
--
-- Population design, sample design and sample execution each get their own template so the audit owner can assign them to
-- different people and certify design/execution independence. No template holds both a design action and SAMPLE_EXECUTE.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('AUDIT_POPULATION_WRITE', 'LEGACY', 'HIGH',     'Enforced by evidence-manifest-svc: define and freeze an audit population'),
    ('AUDIT_POPULATION_READ',  'LEGACY', 'STANDARD', 'Enforced by evidence-manifest-svc: read audit populations'),
    ('SAMPLE_DESIGN_WRITE',    'LEGACY', 'HIGH',     'Enforced by evidence-manifest-svc: design an audit sample over a population'),
    ('SAMPLE_DESIGN_READ',     'LEGACY', 'STANDARD', 'Enforced by evidence-manifest-svc: read audit sample designs'),
    ('SAMPLE_EXECUTE',         'LEGACY', 'HIGH',     'Enforced by evidence-manifest-svc: execute a sample design; kept apart from designing it')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('AUDIT_POPULATION_DESIGNER', 'Audit Population Designer',
     'Define audit populations and read them. Cannot design or execute samples.', 'LEGAL_ENTITY', FALSE),
    ('AUDIT_SAMPLE_DESIGNER', 'Audit Sample Designer',
     'Design audit samples and read populations and designs. Cannot define populations or execute samples.', 'LEGAL_ENTITY', FALSE),
    ('AUDIT_SAMPLE_EXECUTOR', 'Audit Sample Executor',
     'Execute audit samples and read populations and designs. Cannot define populations or design samples.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('AUDIT_POPULATION_DESIGNER', 1, ARRAY['AUDIT_POPULATION_WRITE','AUDIT_POPULATION_READ'], 'Initial template', 'migration:000098'),
    ('AUDIT_SAMPLE_DESIGNER', 1, ARRAY['SAMPLE_DESIGN_WRITE','SAMPLE_DESIGN_READ','AUDIT_POPULATION_READ'], 'Initial template', 'migration:000098'),
    ('AUDIT_SAMPLE_EXECUTOR', 1, ARRAY['SAMPLE_EXECUTE','SAMPLE_DESIGN_READ','AUDIT_POPULATION_READ'], 'Initial template', 'migration:000098')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000098'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
