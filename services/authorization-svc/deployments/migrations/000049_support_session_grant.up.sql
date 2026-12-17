-- Migration 000049: support sessions made from identity support grants (11 Dec 2026).
--
-- identity-context-svc records who asked for help, who helps and who approved
-- (support_contexts, GOV-01). When a grant is approved it publishes
-- identity.support_context.attached; this service turns that into a support
-- session here (ZS-IAM-001 §15), read-only, consented and limited to the
-- person the grant is about, and revokes it on identity.support_context.revoked.
--
--   support_context_id    the identity grant (sup-…) this session was made
--                         from. Unique per tenant, so a redelivered event
--                         makes no second session.
--   subject_principal_id  the person whose records the session may read.
--                         NULL keeps a session tenant-wide, as every session
--                         made by POST /v1/support/sessions is.

ALTER TABLE support_sessions
    ADD COLUMN IF NOT EXISTS support_context_id TEXT,
    ADD COLUMN IF NOT EXISTS subject_principal_id TEXT;

CREATE UNIQUE INDEX IF NOT EXISTS uq_support_sessions_support_context
    ON support_sessions (tenant_id, support_context_id)
    WHERE support_context_id IS NOT NULL;
