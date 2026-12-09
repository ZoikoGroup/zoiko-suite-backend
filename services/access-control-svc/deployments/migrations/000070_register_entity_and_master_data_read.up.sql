-- Migration 000070: register ENTITY_READ and MASTER_DATA_READ, which
-- tenant-entity-registry-svc now enforces on its entity and master-data reads
-- (read gate phase 2, tracker RG-2; doc 05 §3.1; 9 Dec 2026).
--
-- Until now any tenant member read them, a person holding no role at all
-- included. A person now needs the action; a service reading on its own
-- account (a verified mTLS peer) is admitted by the registry without a grant
-- check (idenv.ClassifyReader).
--
--   ENTITY_READ       the entity list, an entity and its status, versions,
--                     as-of view, merge records, hierarchies, jurisdictions,
--                     establishments, addresses and tax identity bundles, and
--                     the registry-number lookup
--   MASTER_DATA_READ  FX sources, rate sets and rates; units and quantity
--                     dimensions; reference sets; dimensions; accounting books;
--                     parties, identifiers and resolution cases; addresses;
--                     registrations; master imports and their operations;
--                     residency policies and regions
--
-- Ownership reads keep ENTITY_OWNERSHIP_VIEW, party contact points
-- PARTY_CONTACT_READ, a registration number's reveal REGISTRATION_NUMBER_REVEAL.
--
-- The entity list is the entity picker of most console pages, and services
-- that forward the caller's envelope (workflow-svc, evidence-requirements-svc,
-- obligations-svc and others) read an entity as that caller. So almost every
-- person needs ENTITY_READ. It is published as its own small template,
-- ENTITY_DIRECTORY_READER, granted beside a person's working role, rather than
-- copied into every archetype. MASTER_DATA_READER does the same for the master
-- data. The read-only archetype carries both (version 6).

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('ENTITY_READ',      'LEGACY', 'STANDARD', 'Enforced by tenant-entity-registry-svc: read the entity directory and entity records (list, entity, status, versions, as-of, merge records, hierarchies, jurisdictions, establishments, addresses, tax identity bundles, registry-number lookup)'),
    ('MASTER_DATA_READ', 'LEGACY', 'STANDARD', 'Enforced by tenant-entity-registry-svc: read reference and master data (FX, units, reference sets, dimensions, accounting books, parties, addresses, registrations, master imports, residency policies and regions)')
ON CONFLICT (action_name) DO NOTHING;

INSERT INTO role_templates (template_code, template_name, default_intent, role_scope_type, is_archetype) VALUES
    ('ENTITY_DIRECTORY_READER', 'Entity Directory Reader', 'Read the entity directory and entity records, the entity picker of the console; granted beside a working role. No master data, no writes.', 'LEGAL_ENTITY', FALSE),
    ('MASTER_DATA_READER',      'Master Data Reader',      'Read reference and master data (FX, units, reference sets, dimensions, books, parties, addresses, registrations, imports, residency); granted beside a working role. No writes.', 'LEGAL_ENTITY', FALSE)
ON CONFLICT (template_code) DO NOTHING;

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('ENTITY_DIRECTORY_READER', 1, ARRAY['ENTITY_READ'], 'Initial template (read gate phase 2, RG-2)', 'migration:000070'),
    ('MASTER_DATA_READER',      1, ARRAY['MASTER_DATA_READ'], 'Initial template (read gate phase 2, RG-2)', 'migration:000070'),
    ('VIEWER_AUDITOR_READ_ONLY', 6, ARRAY['audit_evidence.read','audit_evidence.list','audit_evidence.export',
                                          'WORKFLOW_READ','OBLIGATION_READ','OBLIGATION_DEFINITION_READ','FILING_REQUIREMENT_READ',
                                          'EVIDENCE_REQUIREMENT_READ','EVIDENCE_EVALUATION_READ','GOVERNANCE_DECISION_READ','POLICY_READ',
                                          'GL_BOOK_READ','GL_EVENT_READ','GL_RULE_READ','GL_DIMENSION_READ','GL_RECON_READ','GL_PERIOD_READ',
                                          'GL_FX_RATE_READ','GL_REVALUATION_READ','GL_SNAPSHOT_READ','GL_CLOSE_EVIDENCE_READ',
                                          'GL_CONSOLIDATION_READ','GL_ALLOCATION_READ','GL_POSTING_VIEW','GL_MIGRATION_READ',
                                          'iam.role.read','iam.assignment.read','iam.access_review.read',
                                          'ENTITY_READ','MASTER_DATA_READ'],
                                          'Adds ENTITY_READ and MASTER_DATA_READ: the registry checks its entity and master-data reads (000070, RG-2)', 'migration:000070')
ON CONFLICT (template_code, template_version) DO NOTHING;

DO $$
DECLARE missing TEXT;
BEGIN
    SELECT string_agg(DISTINCT a, ', ') INTO missing
      FROM role_template_versions v, unnest(v.permitted_actions) a
     WHERE NOT EXISTS (SELECT 1 FROM permission_definitions p WHERE p.action_name = a AND p.active_flag);
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'role template actions not in permission_definitions: %', missing;
    END IF;
END
$$;
