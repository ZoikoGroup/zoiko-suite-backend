-- TR-17 (A31): an FX exposure snapshot records the source population it was
-- calculated from. ZS-SVC-E-001 BNK-10 evidence: "Source population hashes";
-- required inputs include "foreign-currency bank balances".
--
-- source_population_hash: "v1:" + sha256 over the sorted canonical lines of
-- every flow, every bank balance counted and every ACTIVE account with no
-- balance (treasury-svc domain.FXSourcePopulation.Hash).
-- bank_balances: the balance records counted (account, balance id, amount,
-- as-of), so the lineage names them.
-- Snapshots calculated before TR-17 keep '' / 0 / [].
ALTER TABLE fx_exposure_snapshots
    ADD COLUMN source_population_hash TEXT NOT NULL DEFAULT '',
    ADD COLUMN source_population_count INTEGER NOT NULL DEFAULT 0 CHECK (source_population_count >= 0),
    ADD COLUMN bank_balances JSONB NOT NULL DEFAULT '[]';

-- Like every other calculated figure (migration 000009), the population is
-- immutable once written.
CREATE OR REPLACE FUNCTION reject_fx_exposure_population_change() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.source_population_hash IS DISTINCT FROM OLD.source_population_hash
        OR NEW.source_population_count IS DISTINCT FROM OLD.source_population_count
        OR NEW.bank_balances IS DISTINCT FROM OLD.bank_balances
    THEN
        RAISE EXCEPTION 'fx exposure snapshot % source population is immutable once written', OLD.snapshot_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_reject_fx_exposure_population_change
    BEFORE UPDATE ON fx_exposure_snapshots
    FOR EACH ROW EXECUTE FUNCTION reject_fx_exposure_population_change();
