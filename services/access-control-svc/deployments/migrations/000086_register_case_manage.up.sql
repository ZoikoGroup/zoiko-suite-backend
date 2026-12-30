-- Migration 000086 (numbered 000079 until the 30 Dec 2026 merge of main, which took 000079): register CASE_MANAGE, and CASE_OPEN beside it (28 Dec 2026).
--
-- workflow-svc's case engine (POST /v1/cases/{case_id}/status) moved a case
-- through triage, progress, waiting, resolution, closure and reopening on
-- WORKFLOW_READ at the platform scope: anyone who could read workflows could
-- close any case in the tenant. A status change now needs CASE_MANAGE on the
-- case's own legal entity, and authorization-svc fails it closed without one.
-- CASE_OPEN (the action a case open is checked with, granted to
-- svc-obligations by authorization-svc 000044) was enforced but never
-- registered here; it is registered with its sibling.
--
-- A resolution, closure or reopening carries a recorded reason and closure is
-- gated on open mandatory work, so the action changes case state but no money,
-- filing or access: STANDARD. Who holds it is a role-design decision; the demo
-- operator gets it beside CASE_OPEN in deployments/scripts/seed-demo-rbac.ps1,
-- so only people who could already open cases can manage them.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('CASE_OPEN',   'LEGACY', 'STANDARD', 'Enforced by workflow-svc: open a case on a legal entity (standalone, linked to a workflow, or from a source milestone such as an obligation clock escalation)'),
    ('CASE_MANAGE', 'LEGACY', 'STANDARD', 'Enforced by workflow-svc: move a case on its legal entity through triage, progress, waiting, resolution, closure and reopening (resolve, close and reopen record a reason)')
ON CONFLICT (action_name) DO NOTHING;
