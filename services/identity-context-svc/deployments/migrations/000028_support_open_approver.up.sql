-- Migration 000028: a support request may leave its approver open (11 Dec 2026).
--
-- A person can now ask for support for themselves (POST /v1/me/support-requests).
-- They do not know who will approve, so the request names no approver: any
-- principal holding IDENTITY_SUPPORT_CONTEXT_APPROVE may approve it, except the
-- requester and the helper, and the one who does is recorded here when they
-- approve. A request that names an approver (POST /v1/context/support) still
-- needs that approver.
--
-- NULL means "open". The existing checks still hold: a NULL approver passes
-- support_contexts_independent_approval_check and
-- support_contexts_requester_not_approver_check, and once someone approves,
-- both apply to the recorded approver.

ALTER TABLE support_contexts ALTER COLUMN approver_principal_id DROP NOT NULL;

COMMENT ON COLUMN support_contexts.approver_principal_id IS
    'Who approved (or, for a request that names one, who must). NULL while a self-service request waits for any eligible approver.';
