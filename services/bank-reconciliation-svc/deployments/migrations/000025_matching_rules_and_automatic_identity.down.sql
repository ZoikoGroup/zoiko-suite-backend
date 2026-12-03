-- Migration: 000025_matching_rules_and_automatic_identity.down.sql
--
-- A pin, a rule version, or an automatic match is evidence of what governed a run. Rolling back would destroy it,
-- so this refuses while any exists.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM reconciliation_run_matching_pins)
       OR EXISTS (SELECT 1 FROM matching_rule_versions)
       OR EXISTS (SELECT 1 FROM matching_rule_sets)
       OR EXISTS (SELECT 1 FROM bank_match_groups WHERE method = 'AUTOMATIC') THEN
        RAISE EXCEPTION 'refusing to roll back 000025: matching rules, run pins or automatic matches exist';
    END IF;
END $$;

DROP TRIGGER IF EXISTS trg_guard_automatic_match_run ON bank_match_groups;
DROP FUNCTION IF EXISTS guard_automatic_match_run();

-- Restore the 000024 guard (without the automatic-identity columns) before dropping them.
CREATE OR REPLACE FUNCTION guard_bank_match_group() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'bank_match_groups are never deleted; reject or reverse them';
    END IF;
    IF (NEW.match_group_id, NEW.tenant_id, NEW.legal_entity_id, NEW.bank_account_id, NEW.method, NEW.book_ref_type,
        NEW.currency, NEW.bank_total, NEW.book_total, NEW.difference, NEW.proposed_by_principal_id, NEW.proposed_at,
        NEW.source, NEW.legacy_issue, NEW.correlation_id, NEW.created_at)
       IS DISTINCT FROM
       (OLD.match_group_id, OLD.tenant_id, OLD.legal_entity_id, OLD.bank_account_id, OLD.method, OLD.book_ref_type,
        OLD.currency, OLD.bank_total, OLD.book_total, OLD.difference, OLD.proposed_by_principal_id, OLD.proposed_at,
        OLD.source, OLD.legacy_issue, OLD.correlation_id, OLD.created_at) THEN
        RAISE EXCEPTION 'bank_match_groups facts are immutable';
    END IF;
    IF NOT ((OLD.status = 'PROPOSED' AND NEW.status IN ('CONFIRMED', 'REJECTED'))
            OR (OLD.status = 'CONFIRMED' AND NEW.status = 'REVERSED')) THEN
        RAISE EXCEPTION 'bank_match_groups status % -> % is not allowed', OLD.status, NEW.status;
    END IF;
    IF OLD.status = 'CONFIRMED' AND (NEW.decided_by_principal_id, NEW.decided_at, NEW.decision_reason)
        IS DISTINCT FROM (OLD.decided_by_principal_id, OLD.decided_at, OLD.decision_reason) THEN
        RAISE EXCEPTION 'a confirmed match''s decision is immutable';
    END IF;
    RETURN NEW;
END $$;

ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_maker_checker;
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_maker_checker CHECK (
    method <> 'MAKER_CHECKER' OR status = 'PROPOSED' OR decided_by_principal_id <> proposed_by_principal_id);
ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_decision;
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_decision CHECK (
    (status = 'PROPOSED') = (decided_by_principal_id IS NULL AND decided_at IS NULL));
ALTER TABLE bank_match_groups DROP CONSTRAINT fk_bank_match_groups_pin;
ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_confidence;
ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_executor_not_blank;
ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_automatic_identity;
ALTER TABLE bank_match_groups DROP CONSTRAINT bank_match_groups_method;
ALTER TABLE bank_match_groups ADD CONSTRAINT bank_match_groups_method CHECK (method IN ('DIRECT', 'MAKER_CHECKER', 'LEGACY'));
ALTER TABLE bank_match_groups
    DROP COLUMN confidence, DROP COLUMN pass_id, DROP COLUMN rules_sha256, DROP COLUMN rule_version_id,
    DROP COLUMN run_id, DROP COLUMN executed_by_principal_id;

DROP TABLE IF EXISTS reconciliation_run_matching_pins;
DROP FUNCTION IF EXISTS guard_run_matching_pin();
ALTER TABLE reconciliation_runs DROP CONSTRAINT IF EXISTS uq_reconciliation_runs_scope;
DROP TABLE IF EXISTS matching_rule_versions;
DROP FUNCTION IF EXISTS guard_matching_rule_version();
DROP TABLE IF EXISTS matching_rule_sets;
DROP FUNCTION IF EXISTS guard_matching_rule_set();

COMMIT;
