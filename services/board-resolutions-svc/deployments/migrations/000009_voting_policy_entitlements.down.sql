-- Refused while any voting-policy evidence exists. The ballots, certifications, identity bindings, entitlement
-- snapshots, proxies, restarts and outside-adoption records are the evidence a decision stands on; dropping them
-- would silently erase it. row_security is turned off first so the check sees every tenant's rows: a role that may
-- bypass row security then counts them all, and one that may not fails the statement, which also refuses.
BEGIN;
SET LOCAL row_security = off;
DO $$
DECLARE
    n BIGINT := 0;
    t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'board_resolution_external_adoptions', 'board_resolution_certifications', 'board_resolution_voting_restarts',
        'board_resolution_ballot_rejections', 'board_resolution_ballots', 'board_resolution_entitlement_conflicts',
        'board_resolution_proxy_delegations', 'board_resolution_entitlements', 'board_resolution_entitlement_snapshots',
        'board_identity_bindings', 'board_voting_policies'] LOOP
        IF to_regclass(t) IS NOT NULL THEN
            EXECUTE format('SELECT count(*) FROM %I', t) INTO n;
            IF n > 0 THEN
                RAISE EXCEPTION 'cannot roll back 000009: % holds % row(s) of voting evidence; archive them first', t, n;
            END IF;
        END IF;
    END LOOP;
    IF EXISTS (SELECT 1 FROM board_resolutions WHERE status = 'ADOPTED_EXTERNAL' OR voting_policy_id IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot roll back 000009: resolutions are bound to a voting policy or adopted outside the service';
    END IF;
END $$;

ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_open_has_quorum;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_open_has_quorum
    CHECK (status IN ('DRAFT','PROPOSED') OR quorum_threshold IS NOT NULL) NOT VALID;
ALTER TABLE board_resolutions DROP CONSTRAINT IF EXISTS board_resolutions_status_known;
ALTER TABLE board_resolutions
    ADD CONSTRAINT board_resolutions_status_known
    CHECK (status IN ('DRAFT','PROPOSED','OPEN','PASSED','FAILED','EXECUTED','SUPERSEDED','ARCHIVED')) NOT VALID;
ALTER TABLE board_resolutions
    DROP COLUMN IF EXISTS voting_policy_id,
    DROP COLUMN IF EXISTS entitlement_snapshot_id,
    DROP COLUMN IF EXISTS voting_round,
    DROP COLUMN IF EXISTS voting_opened_by,
    DROP COLUMN IF EXISTS opened_content_digest,
    DROP COLUMN IF EXISTS opened_policy_hash,
    DROP COLUMN IF EXISTS opened_entitlement_hash,
    DROP COLUMN IF EXISTS adopted_external;
DROP TABLE IF EXISTS board_resolution_external_adoptions, board_resolution_certifications,
    board_resolution_voting_restarts, board_resolution_ballot_rejections, board_resolution_ballots,
    board_resolution_entitlement_conflicts, board_resolution_proxy_delegations, board_resolution_entitlements,
    board_resolution_entitlement_snapshots, board_identity_bindings, board_voting_policies;
DROP FUNCTION IF EXISTS board_external_adoption_guard();
DROP FUNCTION IF EXISTS board_proxy_delegation_guard();
DROP FUNCTION IF EXISTS board_identity_binding_guard();
DROP FUNCTION IF EXISTS board_voting_policy_guard();
DROP FUNCTION IF EXISTS board_voting_bump_row_version();
COMMIT;
