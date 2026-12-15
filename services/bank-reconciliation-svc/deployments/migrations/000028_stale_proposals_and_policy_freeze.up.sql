-- Migration: 000028_stale_proposals_and_policy_freeze.up.sql
-- BR-17g: a stale automatic proposal cannot be confirmed, and a run's policy is frozen once it leaves DRAFT.
--
-- 1. Stale proposals. An AUTOMATIC match group is proposed by the matching engine for one run (bank_match_groups
--    .run_id, with the rule version and digest that run is pinned to; migration 000025). If that run is later
--    superseded, its proposals stay PROPOSED and could still be confirmed by a checker, putting a match made under
--    a retired run's rules onto lines the successor run now owns. The rule: an automatic proposal can be CONFIRMED
--    only while its run can still change (not DRAFT, CERTIFIED, SUPERSEDED or FAILED, and not superseded_by anyone),
--    the same predicate that already governs recording an automatic match (guard_automatic_match_run). REJECT stays
--    allowed: a checker must be able to clear a stale proposal. The pin cannot disagree with the group, because the
--    group's foreign key already names the run's own (rule version, digest) and a pin is sealed once.
--
-- 2. Policy freeze. BindPolicy is DRAFT-only in the service, but nothing below it stopped another writer from
--    changing the policy a run is judged against (policy id and version, and the thresholds copied onto the run)
--    after the run had started, or been certified. The columns are now immutable once OLD.status is not DRAFT.
--
-- Both raise check_violation (23514) with a stable marker the service maps to HTTP 409
-- (`stale_automatic_proposal`, `run_policy_frozen`).
--
-- Not covered here (BR-17c): the trigger reads committed state, so it does not by itself serialise a confirm against
-- a supersede in flight; the service closes that race for its own paths by locking the run row FOR SHARE before it
-- judges the proposal.
--
-- Re-runnable (each trigger is dropped first; see TestMigration000015DownGuard). No existing row is validated.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE OR REPLACE FUNCTION guard_stale_automatic_confirm() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    run_status     VARCHAR(32);
    run_superseded UUID;
BEGIN
    SELECT status, superseded_by_run_id INTO run_status, run_superseded
    FROM reconciliation_runs WHERE run_id = NEW.run_id AND tenant_id = NEW.tenant_id;
    IF NOT FOUND OR run_status IN ('DRAFT', 'CERTIFIED', 'SUPERSEDED', 'FAILED') OR run_superseded IS NOT NULL THEN
        RAISE EXCEPTION 'stale_automatic_proposal: an automatic proposal of a % run cannot be confirmed; reject it and let the current run propose again',
            COALESCE(run_status, 'missing')
            USING ERRCODE = '23514', CONSTRAINT = 'stale_automatic_proposal';
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_stale_automatic_confirm ON bank_match_groups;
CREATE TRIGGER trg_guard_stale_automatic_confirm BEFORE UPDATE OF status ON bank_match_groups
    FOR EACH ROW WHEN (NEW.method = 'AUTOMATIC' AND OLD.status = 'PROPOSED' AND NEW.status = 'CONFIRMED')
    EXECUTE FUNCTION guard_stale_automatic_confirm();

CREATE OR REPLACE FUNCTION guard_run_policy_frozen() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'run_policy_frozen: the policy of a % reconciliation run cannot be changed; only a DRAFT run can be bound to a policy', OLD.status
        USING ERRCODE = '23514', CONSTRAINT = 'run_policy_frozen';
END $$;

DROP TRIGGER IF EXISTS trg_guard_run_policy_frozen ON reconciliation_runs;
CREATE TRIGGER trg_guard_run_policy_frozen BEFORE UPDATE OF policy_id, policy_version, max_unmatched_count,
        max_unmatched_pct, max_unresolved_amount, policy_currency ON reconciliation_runs
    FOR EACH ROW WHEN (OLD.status <> 'DRAFT' AND (
        (NEW.policy_id, NEW.policy_version, NEW.max_unmatched_count, NEW.max_unmatched_pct, NEW.max_unresolved_amount,
         NEW.policy_currency)
        IS DISTINCT FROM
        (OLD.policy_id, OLD.policy_version, OLD.max_unmatched_count, OLD.max_unmatched_pct, OLD.max_unresolved_amount,
         OLD.policy_currency)))
    EXECUTE FUNCTION guard_run_policy_frozen();

COMMIT;
