-- Migration 000109: the read action for the historical evidence quarantine list of contract-lifecycle-svc
-- (GET /v1/contracts/{id}/historical-evidence, x-required-action CONTRACT_HISTORICAL_EVIDENCE_READ).
-- Deny-by-default, risk tier STANDARD, with its own single-action LEGAL_ENTITY template. Nothing is granted to any existing
-- role, bundle or principal: CONTRACT_HISTORICAL_EVIDENCE_INTAKE and CONTRACT_HISTORICAL_EVIDENCE_REVIEW (000108) do not confer it.
INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CONTRACT_HISTORICAL_EVIDENCE_READ', 'LEGACY', 'STANDARD', 'Enforced by contract-lifecycle-svc: list historical evidence taken in for a contract. Read only; not conferred by intake or review')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('CONTRACT_HISTORICAL_READER_ROLE', 'Contract Historical Evidence Reader', 'List historical evidence taken in for a contract. Read only; holds nothing else.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('CONTRACT_HISTORICAL_READER_ROLE', 1, ARRAY['CONTRACT_HISTORICAL_EVIDENCE_READ'], 'Initial template', 'migration:000109')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE v.published_by = 'migration:000109'
       AND NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
