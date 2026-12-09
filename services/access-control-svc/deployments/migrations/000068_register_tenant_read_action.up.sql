-- Migration 000068: register TENANT_READ, which tenant-entity-registry-svc now
-- enforces on its tenant-administration reads (doc 05 §3.1; 9 Dec 2026): the
-- tenant record, defaults, host bindings, lifecycle history, workspaces,
-- residency region and registry summary. Until now tenant membership alone was
-- enough, so a person holding no role at all read them. A service reading on
-- its own account is admitted by the identity gate's peer allow-list.
--
-- The entity list and entity reads are not gated yet (phase 1): twelve console
-- pages use the entity list as a picker for every kind of user.
-- Who holds it is a role-design decision, so no role template is created here.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('TENANT_READ', 'LEGACY', 'STANDARD', 'Enforced by tenant-entity-registry-svc: read the tenant record, defaults, host bindings, lifecycle history, workspaces, residency region and registry summary')
ON CONFLICT (action_name) DO NOTHING;
