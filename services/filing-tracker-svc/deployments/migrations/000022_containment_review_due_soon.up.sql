-- 000022: containment review-due-soon alert (directive ZS-LEG-DEC-083 F6, with D13: expiry is a review deadline, never a release).
--
-- An ENGAGED switch (per-entity or tenant-wide) whose review deadline falls inside the configured window is announced ONCE
-- (one review-due-soon event, one audit row). The alert never writes to a switch. The only addition is the dedupe: a partial
-- unique index on each audit table, at most one REVIEW_DUE_SOON row per switch (a switch has one review deadline, so that is
-- one alert per switch per window). It makes every pass of the sweep idempotent. The cross-tenant SELECT-only scan policies it
-- reads through are the ones migration 000021 created; nothing here touches a switch row, a gate or a policy.
BEGIN;

CREATE UNIQUE INDEX IF NOT EXISTS uq_containment_audit_review_due_soon ON legal_containment_audit (tenant_id, switch_id)
    WHERE action = 'REVIEW_DUE_SOON';
CREATE UNIQUE INDEX IF NOT EXISTS uq_tenant_containment_audit_review_due_soon ON legal_tenant_containment_audit (tenant_id, tenant_switch_id)
    WHERE action = 'REVIEW_DUE_SOON';

COMMIT;
