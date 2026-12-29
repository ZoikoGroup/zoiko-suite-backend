-- 000051 (16 Dec 2026, Governance Log walkthrough step 11): repeated identical
-- refusals are relayed to the governance ledger as ONE record per time bucket
-- with an attempt count, instead of one record per refused call (one person
-- without access left ~59 ledger rows in 15 minutes). Every individual check
-- stays in access_decision_log.
--
-- collapse_key = tenant | principal | action | legal entity | bucket start.
-- Only DENY records carry one (AUTHZ_LEDGER_DENY_COLLAPSE_WINDOW > 0); a NULL
-- key is an ordinary one-record-per-decision row, as before.
ALTER TABLE decision_log_outbox ADD COLUMN IF NOT EXISTS collapse_key VARCHAR(512);

CREATE UNIQUE INDEX IF NOT EXISTS uq_decision_log_outbox_collapse_key
    ON decision_log_outbox (collapse_key)
    WHERE collapse_key IS NOT NULL;

COMMENT ON COLUMN decision_log_outbox.collapse_key IS
    'tenant|principal|action|entity|bucket: identical DENYs in one bucket share one ledger record (000051).';
