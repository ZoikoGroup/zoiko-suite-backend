-- Migration 000078: register GATEWAY_DIAGNOSTICS_READ (15 Dec 2026).
--
-- The console's Gateway Authentication page (/admin/gateway) and its "Verify my
-- session" tool explain how the edge decides: which identity headers backends
-- trust, what the edge strips, and when a check fails open (risk engine down on
-- a read, the stale tenant-context window). That is operator knowledge, and
-- until now any signed-in person could open the page. The console now asks
-- authorization-svc for this action before it renders either, and refuses on
-- anything but GRANTED (fail closed). gateway-auth-svc's own probes stay public:
-- the action guards the explanation, not the service.
--
-- Read-only, so STANDARD. Who holds it is a role-design decision (platform and
-- security operators), so no role template is created here; the demo operator
-- gets it from deployments/scripts/seed-demo-rbac.ps1.

INSERT INTO permission_definitions (action_name, naming, risk_tier, description) VALUES
    ('GATEWAY_DIAGNOSTICS_READ', 'LEGACY', 'STANDARD', 'Enforced by the console: open the Gateway Authentication diagnostics page and its verify tool (how the edge decides, which headers backends trust, when checks fail open)')
ON CONFLICT (action_name) DO NOTHING;
