-- Migration: 000046_item_clearing_currency.down.sql
-- Restores the 000036 transition guard (no currency rule). No data is touched.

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

COMMIT;
