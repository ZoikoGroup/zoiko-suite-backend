-- Migration 000069: the read-only archetype reads the access catalogue
-- (tracker RG-5; decided 9 Dec 2026).
--
-- Since 000067 the access-control reads are checked: the role catalogue needs
-- iam.role.read, assignments iam.assignment.read, review campaigns
-- iam.access_review.read. VIEWER_AUDITOR_READ_ONLY v4 carried none of them, so
-- an auditor made from it could not open Roles & Access, the very surface an
-- access audit reviews. Version 5 keeps every action of version 4 and adds the
-- three reads. All three are read-only and STANDARD risk; none grants, revokes,
-- approves or edits anything.
--
-- Versions are append-only: roles made from v1..v4 keep their actions until
-- their owner upgrades them to v5.

INSERT INTO role_template_versions (template_code, template_version, permitted_actions, change_note, published_by) VALUES
    ('VIEWER_AUDITOR_READ_ONLY', 5, ARRAY['audit_evidence.read','audit_evidence.list','audit_evidence.export',
                                          'WORKFLOW_READ','OBLIGATION_READ','OBLIGATION_DEFINITION_READ','FILING_REQUIREMENT_READ',
                                          'EVIDENCE_REQUIREMENT_READ','EVIDENCE_EVALUATION_READ','GOVERNANCE_DECISION_READ','POLICY_READ',
                                          'GL_BOOK_READ','GL_EVENT_READ','GL_RULE_READ','GL_DIMENSION_READ','GL_RECON_READ','GL_PERIOD_READ',
                                          'GL_FX_RATE_READ','GL_REVALUATION_READ','GL_SNAPSHOT_READ','GL_CLOSE_EVIDENCE_READ',
                                          'GL_CONSOLIDATION_READ','GL_ALLOCATION_READ','GL_POSTING_VIEW','GL_MIGRATION_READ',
                                          'iam.role.read','iam.assignment.read','iam.access_review.read'],
                                          'Adds iam.role.read, iam.assignment.read and iam.access_review.read: an auditor reads the role catalogue, assignments and review campaigns (000069, RG-5)', 'migration:000069')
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
