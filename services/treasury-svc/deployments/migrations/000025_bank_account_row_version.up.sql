-- TR-18 (treasury A8): ZS-SVC-E-001 §4 "Mutable aggregates use
-- expected-version/ETag semantics."
--
-- row_version is a bank account's version: 1 for every existing and new
-- account, one more on every UPDATE. The trigger sets it, so no write path
-- can skip or choose it. The API returns it as the account's ETag, and every
-- account command must name the version it was decided on; the store checks
-- it in the same UPDATE (treasury-svc internal/store/bnk01_store.go), so two
-- people acting on the same account cannot both succeed against one version.
ALTER TABLE bank_accounts
    ADD COLUMN row_version BIGINT NOT NULL DEFAULT 1 CHECK (row_version >= 1);

CREATE OR REPLACE FUNCTION bump_bank_account_row_version() RETURNS TRIGGER AS $$
BEGIN
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_bump_bank_account_row_version
    BEFORE UPDATE ON bank_accounts
    FOR EACH ROW EXECUTE FUNCTION bump_bank_account_row_version();
