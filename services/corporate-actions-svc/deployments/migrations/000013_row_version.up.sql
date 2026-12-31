-- Optimistic concurrency: a row_version on the aggregates that have state transitions.
--
-- row_version starts at 1 and the BEFORE UPDATE trigger adds 1 on every UPDATE, so it counts the changes the row
-- has been through. Callers MAY send it back as expected_version (body) or X-Expected-Version (header) on a
-- state-changing route; the service compares it with the locked row and answers 409 version_conflict when it has
-- moved. A caller that sends nothing is unaffected.
--
-- Only the five aggregates with approve / execute / transition / amend commands carry it. The history and ledger
-- tables (corporate_record_events, corporate_record_filings, corporate_record_checks, officer_appointment_events,
-- officer_filings, ownership_snapshots, outbox_*) are append-only and are not touched. The existing guard and
-- append-only triggers are not replaced: they only compare the fact columns, and row_version is not one of them.
ALTER TABLE corporate_actions            ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE corporate_records            ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE share_transactions           ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE officer_appointments         ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;
ALTER TABLE beneficial_owner_declarations ADD COLUMN IF NOT EXISTS row_version BIGINT NOT NULL DEFAULT 1;

CREATE OR REPLACE FUNCTION corp_bump_row_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_corporate_actions_row_version ON corporate_actions;
CREATE TRIGGER trg_corporate_actions_row_version BEFORE UPDATE ON corporate_actions
    FOR EACH ROW EXECUTE FUNCTION corp_bump_row_version();
DROP TRIGGER IF EXISTS trg_corporate_records_row_version ON corporate_records;
CREATE TRIGGER trg_corporate_records_row_version BEFORE UPDATE ON corporate_records
    FOR EACH ROW EXECUTE FUNCTION corp_bump_row_version();
DROP TRIGGER IF EXISTS trg_share_transactions_row_version ON share_transactions;
CREATE TRIGGER trg_share_transactions_row_version BEFORE UPDATE ON share_transactions
    FOR EACH ROW EXECUTE FUNCTION corp_bump_row_version();
DROP TRIGGER IF EXISTS trg_officer_appointments_row_version ON officer_appointments;
CREATE TRIGGER trg_officer_appointments_row_version BEFORE UPDATE ON officer_appointments
    FOR EACH ROW EXECUTE FUNCTION corp_bump_row_version();
DROP TRIGGER IF EXISTS trg_beneficial_owner_row_version ON beneficial_owner_declarations;
CREATE TRIGGER trg_beneficial_owner_row_version BEFORE UPDATE ON beneficial_owner_declarations
    FOR EACH ROW EXECUTE FUNCTION corp_bump_row_version();
