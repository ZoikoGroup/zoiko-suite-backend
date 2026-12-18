-- Optional optimistic concurrency. The three mutable aggregates (counterparties, relationships, opportunities) carry a
-- row_version that starts at 1 and is incremented by a BEFORE UPDATE trigger on every update, so no write path can
-- forget it. Append-only/ledger tables (interactions, opportunity_stage_transitions, consent_records,
-- commercial_object_links, idempotency_keys, eventing_outbox) are not touched.
BEGIN;

ALTER TABLE counterparties ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE relationships  ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE opportunities  ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;

ALTER TABLE counterparties DROP CONSTRAINT IF EXISTS counterparties_row_version_positive;
ALTER TABLE counterparties ADD CONSTRAINT counterparties_row_version_positive CHECK (row_version >= 1);
ALTER TABLE relationships  DROP CONSTRAINT IF EXISTS relationships_row_version_positive;
ALTER TABLE relationships  ADD CONSTRAINT relationships_row_version_positive CHECK (row_version >= 1);
ALTER TABLE opportunities  DROP CONSTRAINT IF EXISTS opportunities_row_version_positive;
ALTER TABLE opportunities  ADD CONSTRAINT opportunities_row_version_positive CHECK (row_version >= 1);

CREATE OR REPLACE FUNCTION counterparty_bump_row_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_counterparties_row_version ON counterparties;
CREATE TRIGGER trg_counterparties_row_version BEFORE UPDATE ON counterparties
    FOR EACH ROW EXECUTE FUNCTION counterparty_bump_row_version();
DROP TRIGGER IF EXISTS trg_relationships_row_version ON relationships;
CREATE TRIGGER trg_relationships_row_version BEFORE UPDATE ON relationships
    FOR EACH ROW EXECUTE FUNCTION counterparty_bump_row_version();
DROP TRIGGER IF EXISTS trg_opportunities_row_version ON opportunities;
CREATE TRIGGER trg_opportunities_row_version BEFORE UPDATE ON opportunities
    FOR EACH ROW EXECUTE FUNCTION counterparty_bump_row_version();

COMMIT;
