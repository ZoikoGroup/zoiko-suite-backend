-- Optional optimistic concurrency for the aggregates that have state
-- transitions: contracts, legal_matters and ip_assets. row_version starts at 1
-- and is bumped by a BEFORE UPDATE trigger on every UPDATE, so a caller that
-- read version N can state expected_version=N and be refused if anything else
-- changed the row in between. History and ledger tables are untouched, and the
-- existing guard triggers are not altered.
BEGIN;

CREATE OR REPLACE FUNCTION bump_row_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['contracts', 'legal_matters', 'ip_assets'] LOOP
        EXECUTE format('ALTER TABLE %I ADD COLUMN IF NOT EXISTS row_version bigint NOT NULL DEFAULT 1', t);
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%s_row_version ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%s_row_version BEFORE UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION bump_row_version()', t, t);
    END LOOP;
END $$;

COMMIT;
