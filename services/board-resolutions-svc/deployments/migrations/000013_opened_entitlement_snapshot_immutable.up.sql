-- L19: the entitlement snapshot voting opened under is frozen, in the database as well as in the store.
--
-- Opening voting records, on the resolution, the snapshot reference (entitlement_snapshot_id), its digest
-- (opened_entitlement_hash), the as-of date of the population (roster_as_of, the snapshot's record date), the policy it
-- was opened under (voting_policy_id, opened_policy_hash) and, for a register-referenced snapshot, the register read it
-- names (roster_snapshot_id). The snapshot rows themselves are already append-only (000009). This trigger closes the
-- remaining gap: once a voting round has frozen those columns, no UPDATE can change them. The one sanctioned path is the
-- controlled restart, which moves the resolution back to PROPOSED in the next voting round and clears them; a new
-- snapshot is then frozen by the next open.
BEGIN;

CREATE OR REPLACE FUNCTION board_resolution_frozen_population_guard() RETURNS trigger AS $$
BEGIN
    IF OLD.opened_entitlement_hash IS NULL THEN
        RETURN NEW;
    END IF;
    IF NEW.entitlement_snapshot_id IS DISTINCT FROM OLD.entitlement_snapshot_id
       OR NEW.opened_entitlement_hash IS DISTINCT FROM OLD.opened_entitlement_hash
       OR NEW.opened_policy_hash IS DISTINCT FROM OLD.opened_policy_hash
       OR NEW.voting_policy_id IS DISTINCT FROM OLD.voting_policy_id
       OR NEW.roster_as_of IS DISTINCT FROM OLD.roster_as_of
       OR NEW.roster_snapshot_id IS DISTINCT FROM OLD.roster_snapshot_id THEN
        IF NOT (NEW.status = 'PROPOSED' AND NEW.voting_round = OLD.voting_round + 1) THEN
            RAISE EXCEPTION 'the entitlement snapshot a voting round opened under is frozen; restart voting to change it'
                USING ERRCODE = 'check_violation';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_board_resolutions_frozen_population ON board_resolutions;
CREATE TRIGGER trg_board_resolutions_frozen_population BEFORE UPDATE ON board_resolutions
    FOR EACH ROW EXECUTE FUNCTION board_resolution_frozen_population_guard();

COMMIT;
