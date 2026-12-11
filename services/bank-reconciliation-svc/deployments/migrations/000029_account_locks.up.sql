-- Migration: 000029_account_locks.up.sql
-- BR-17c: writers are serialised with certification by transaction-scoped advisory locks.
--
-- The defect. Triggers that read committed state (BR-17a) refuse a write to a CERTIFIED day, but they cannot stop
-- a write that commits while a certification is still reading: the certificate then counts a line the books no
-- longer show (scratch: a guard-only variant diverged in 120 of 150 and 144 of 150 trials). Row locks do not fix
-- it either: a run-row lock does not exist before the run does, and under sustained writers a waiting certifier is
-- starved (lock_timeout is per wait). An advisory lock per key has neither problem.
--
-- The design.
--   account lock      bankrec_account_key(tenant, account)           one per bank account
--   account-day lock  bankrec_account_day_key(tenant, account, date) one per account and statement date
--   key = first 8 bytes of SHA-256 over 'bankrec:acct:v1|tenant|acct' and 'bankrec:acctday:v1|tenant|acct|date',
--   read as a signed 64-bit integer. The service computes the same keys (key-equality test).
--   Run-level operations (start, freeze, certify, supersede) take BOTH EXCLUSIVE, always account then day.
--   Item declare/approve/reject take both SHARED (the service, blocking, with a lock timeout).
--   Writers that reach the database any other way are caught here: statement-level AFTER triggers TRY the shared
--   lock and raise 55P03 (lock_not_available) when a certification holds it. They never block: a blocking lock
--   inside a trigger waits while holding row locks, which deadlocks against a certifier that needs those rows.
--     statement_lines    insert, update, delete  -> account-day lock, shared  (every matching flow updates a line,
--                                                   so this one choke point covers groups and allocations too)
--     reconciling_items  insert, update          -> account lock, shared     (an item is read by every later
--                                                   day's balance proof, so only the account lock is enough)
--   A transaction that holds a lock exclusive is never refused its own shared lock.
-- ORDER MATTERS. PostgreSQL fires triggers of one kind in name order, and BR-17a's certified-evidence guards read the run's
-- status. If they ran first, a writer could pass that check just before a certification committed and then win the
-- lock just after it released it (found by the soak test, 1 trial in 40): its write would commit under a certificate
-- that does not count it. The lock triggers are therefore named trg_acct_lock_* so they sort before trg_guard_*, and
-- every later check sees the state after the lock. A test pins this order.
-- READ COMMITTED is mandatory (a REPEATABLE READ snapshot is taken before the lock is won); the service refuses
-- to take the locks otherwise.
--
-- Re-runnable (each trigger is dropped first; see TestMigration000015DownGuard). No data is read or rewritten.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE OR REPLACE FUNCTION bankrec_account_key(p_tenant uuid, p_acct uuid) RETURNS bigint
LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT ('x' || encode(substring(sha256(convert_to('bankrec:acct:v1|' || p_tenant::text || '|' || p_acct::text, 'UTF8')) from 1 for 8), 'hex'))::bit(64)::bigint
$$;

CREATE OR REPLACE FUNCTION bankrec_account_day_key(p_tenant uuid, p_acct uuid, p_date date) RETURNS bigint
LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT ('x' || encode(substring(sha256(convert_to('bankrec:acctday:v1|' || p_tenant::text || '|' || p_acct::text || '|' || to_char(p_date, 'YYYY-MM-DD'), 'UTF8')) from 1 for 8), 'hex'))::bit(64)::bigint
$$;

-- Does THIS session hold the advisory lock for the key, and (when p_exclusive) in exclusive mode?
-- pg_locks shows a 64-bit advisory key as classid (high 32 bits) and objid (low 32 bits), objsubid = 1.
CREATE OR REPLACE FUNCTION bankrec_holds_lock(p_key bigint, p_exclusive boolean) RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM pg_locks l
        WHERE l.locktype = 'advisory' AND l.pid = pg_backend_pid() AND l.granted AND l.objsubid = 1
          AND (l.classid::text::numeric * 4294967296 + l.objid::text::numeric)
              = (p_key::numeric + CASE WHEN p_key < 0 THEN 18446744073709551616 ELSE 0 END)
          AND (NOT p_exclusive OR l.mode = 'ExclusiveLock'))
$$;

CREATE OR REPLACE FUNCTION bankrec_try_lock_day_shared(p_tenant uuid, p_acct uuid, p_date date) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF NOT pg_try_advisory_xact_lock_shared(bankrec_account_day_key(p_tenant, p_acct, p_date)) THEN
        RAISE EXCEPTION 'reconciliation_busy: a run for this bank account and date is being certified or frozen; retry'
            USING ERRCODE = '55P03';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION bankrec_try_lock_account_shared(p_tenant uuid, p_acct uuid) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF NOT pg_try_advisory_xact_lock_shared(bankrec_account_key(p_tenant, p_acct)) THEN
        RAISE EXCEPTION 'reconciliation_busy: a run for this bank account is being certified or frozen; retry'
            USING ERRCODE = '55P03';
    END IF;
END $$;

-- ── statement_lines ─────────────────────────────────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION bankrec_lock_lines_new() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM bankrec_try_lock_day_shared(d.tenant_id, d.bank_account_id, d.statement_date)
    FROM (SELECT DISTINCT tenant_id, bank_account_id, statement_date FROM new_rows) d;
    RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION bankrec_lock_lines_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM bankrec_try_lock_day_shared(d.tenant_id, d.bank_account_id, d.statement_date)
    FROM (SELECT tenant_id, bank_account_id, statement_date FROM new_rows
          UNION
          SELECT tenant_id, bank_account_id, statement_date FROM old_rows) d;
    RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION bankrec_lock_lines_old() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM bankrec_try_lock_day_shared(d.tenant_id, d.bank_account_id, d.statement_date)
    FROM (SELECT DISTINCT tenant_id, bank_account_id, statement_date FROM old_rows) d;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_acct_lock_statement_lines_insert ON statement_lines;
CREATE TRIGGER trg_acct_lock_statement_lines_insert AFTER INSERT ON statement_lines
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION bankrec_lock_lines_new();
DROP TRIGGER IF EXISTS trg_acct_lock_statement_lines_update ON statement_lines;
CREATE TRIGGER trg_acct_lock_statement_lines_update AFTER UPDATE ON statement_lines
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION bankrec_lock_lines_update();
DROP TRIGGER IF EXISTS trg_acct_lock_statement_lines_delete ON statement_lines;
CREATE TRIGGER trg_acct_lock_statement_lines_delete AFTER DELETE ON statement_lines
    REFERENCING OLD TABLE AS old_rows FOR EACH STATEMENT EXECUTE FUNCTION bankrec_lock_lines_old();

-- ── reconciling_items ───────────────────────────────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION bankrec_lock_items_new() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM bankrec_try_lock_account_shared(d.tenant_id, d.bank_account_id)
    FROM (SELECT DISTINCT tenant_id, bank_account_id FROM new_rows) d;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_acct_lock_reconciling_items_insert ON reconciling_items;
CREATE TRIGGER trg_acct_lock_reconciling_items_insert AFTER INSERT ON reconciling_items
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION bankrec_lock_items_new();
DROP TRIGGER IF EXISTS trg_acct_lock_reconciling_items_update ON reconciling_items;
CREATE TRIGGER trg_acct_lock_reconciling_items_update AFTER UPDATE ON reconciling_items
    REFERENCING NEW TABLE AS new_rows FOR EACH STATEMENT EXECUTE FUNCTION bankrec_lock_items_new();

COMMIT;
