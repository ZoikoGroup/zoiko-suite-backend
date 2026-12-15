-- Migration: 000036_item_clearing_rules.up.sql
-- BR-17f, per CTO directive ZS-BNK05-CTO-001 D2 (proposed 2026-12-09; owner sign-off, Accounting and Finance Controls,
-- pending; the controls only ever refuse, so applying this migration cannot loosen anything).
--
-- The defect (scratch, 2026-12-05): an outstanding item cleared by an EARLIER-dated run left a day's stored certificate
-- disagreeing with its own history (stored unexplained 0, history 200). D2 rules, enforced here as the database's own
-- backstop to the service checks (raw SQL, a bug or a second writer cannot get round them):
--   D2.1  an item is cleared only by a run with a statement date STRICTLY AFTER the declaring run's, for the same
--         tenant, legal entity and bank account, and a run that is still live;
--   D2.3  a pending item is decided (approved or rejected) only while its declaring run is still open: no amendment of
--         a certified run's evidence;
--   D2.4  no double counting: an item cannot be declared for a journal that is already matched to a bank line, or that
--         another live item (of a run that is not superseded or failed) already explains.
-- (D2.2, carry only from certified origins, is in the balance proof and the clearing statement, not a trigger: it is a
-- read rule.) Business dates are compared, not timestamps.
--
-- No existing row is validated: the triggers judge new writes only. Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE OR REPLACE FUNCTION guard_reconciling_item_rules() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    declaring RECORD;
    clearing  RECORD;
BEGIN
    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        RETURN NEW;
    END IF;

    SELECT status, statement_date INTO declaring FROM reconciliation_runs WHERE run_id = OLD.run_id AND tenant_id = OLD.tenant_id;

    IF OLD.status = 'PENDING_APPROVAL' AND NEW.status IN ('APPROVED', 'REJECTED') THEN
        IF declaring.status IN ('CERTIFIED', 'SUPERSEDED', 'FAILED') THEN
            PERFORM bankrec_insert_guard_failed('a reconciling item decision',
                format('cannot be made on an item of a %s run; late data goes through supersession, not an amendment', declaring.status));
        END IF;
    ELSIF NEW.status = 'CLEARED' THEN
        SELECT status, statement_date, bank_account_id, legal_entity_id INTO clearing
        FROM reconciliation_runs WHERE run_id = NEW.cleared_by_run_id AND tenant_id = NEW.tenant_id;
        IF NOT FOUND THEN
            PERFORM bankrec_insert_guard_failed('a reconciling item clearance', 'must name an existing clearing run');
        END IF;
        IF clearing.bank_account_id IS DISTINCT FROM OLD.bank_account_id OR clearing.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id THEN
            PERFORM bankrec_insert_guard_failed('a reconciling item clearance', 'must come from a run for the same legal entity and bank account');
        END IF;
        IF clearing.status IN ('SUPERSEDED', 'FAILED') THEN
            PERFORM bankrec_insert_guard_failed('a reconciling item clearance', format('cannot come from a %s run', clearing.status));
        END IF;
        IF clearing.statement_date <= declaring.statement_date THEN
            PERFORM bankrec_insert_guard_failed('a reconciling item clearance',
                format('needs a clearing run dated strictly after the declaring run (%s is not after %s)', clearing.statement_date, declaring.statement_date));
        END IF;
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_reconciling_item_rules ON reconciling_items;
CREATE TRIGGER trg_guard_reconciling_item_rules BEFORE UPDATE ON reconciling_items
    FOR EACH ROW EXECUTE FUNCTION guard_reconciling_item_rules();

CREATE OR REPLACE FUNCTION guard_reconciling_item_no_double_count() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Two declarations for one journal, in different runs or accounts, serialise here and see each other.
    PERFORM pg_advisory_xact_lock(hashtextextended('bankrec:item-journal:v1|' || NEW.tenant_id::text || '|' || NEW.journal_id, 0));
    IF EXISTS (SELECT 1 FROM bank_match_group_book_items bk
               WHERE bk.tenant_id = NEW.tenant_id AND bk.ref_type = 'JOURNAL' AND bk.ref_id = NEW.journal_id AND bk.active) THEN
        PERFORM bankrec_insert_guard_failed('a reconciling item', 'cannot be declared for a journal that is already matched to a bank line');
    END IF;
    IF EXISTS (SELECT 1 FROM reconciling_items ri
               JOIN reconciliation_runs r ON r.run_id = ri.run_id AND r.tenant_id = ri.tenant_id
               WHERE ri.tenant_id = NEW.tenant_id AND ri.journal_id = NEW.journal_id AND ri.run_id <> NEW.run_id
                 AND ri.status IN ('PENDING_APPROVAL', 'APPROVED') AND r.status NOT IN ('SUPERSEDED', 'FAILED')) THEN
        PERFORM bankrec_insert_guard_failed('a reconciling item', 'cannot be declared for a journal that another live reconciling item already explains');
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_reconciling_item_no_double_count ON reconciling_items;
CREATE TRIGGER trg_guard_reconciling_item_no_double_count BEFORE INSERT ON reconciling_items
    FOR EACH ROW EXECUTE FUNCTION guard_reconciling_item_no_double_count();

COMMIT;
