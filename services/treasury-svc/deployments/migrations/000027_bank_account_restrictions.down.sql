-- Refuses while any restriction request exists (they are the record of who
-- restricted, released and attested what) or any cash position records a
-- restriction status.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM bank_account_restriction_requests) THEN
        RAISE EXCEPTION '000027 down refused: bank account restrictions are recorded';
    END IF;
    -- Dropping the columns would erase which positions were partial, and the
    -- figures callers declared.
    IF EXISTS (SELECT 1 FROM cash_position_snapshots
               WHERE restrictions_unknown OR declared_restricted_amount IS NOT NULL) THEN
        RAISE EXCEPTION '000027 down refused: cash positions record restriction status';
    END IF;
END $$;

CREATE OR REPLACE FUNCTION reject_cash_position_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'cash_position_snapshots rows are never deleted';
    END IF;
    IF OLD.status = 'SUPERSEDED' THEN
        RAISE EXCEPTION 'cash position snapshot % is SUPERSEDED and can no longer be modified', OLD.snapshot_id;
    END IF;
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
        OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
        OR NEW.reporting_currency IS DISTINCT FROM OLD.reporting_currency
        OR NEW.as_of_timestamp IS DISTINCT FROM OLD.as_of_timestamp
        OR NEW.bank_balance IS DISTINCT FROM OLD.bank_balance
        OR NEW.restricted_amount IS DISTINCT FROM OLD.restricted_amount
        OR NEW.pending_ap_commitments IS DISTINCT FROM OLD.pending_ap_commitments
        OR NEW.payroll_obligations IS DISTINCT FROM OLD.payroll_obligations
        OR NEW.tax_liabilities IS DISTINCT FROM OLD.tax_liabilities
        OR NEW.available_cash IS DISTINCT FROM OLD.available_cash
        OR NEW.fx_rate_version IS DISTINCT FROM OLD.fx_rate_version
        OR NEW.account_breakdown IS DISTINCT FROM OLD.account_breakdown
        OR NEW.has_stale_component IS DISTINCT FROM OLD.has_stale_component
        OR NEW.calculated_by_principal_id IS DISTINCT FROM OLD.calculated_by_principal_id
        OR NEW.correlation_id IS DISTINCT FROM OLD.correlation_id
        OR NEW.created_at IS DISTINCT FROM OLD.created_at
    THEN
        RAISE EXCEPTION 'cash position snapshot % calculated figures are immutable once written', OLD.snapshot_id;
    END IF;
    IF OLD.superseded_by IS NOT NULL AND NEW.superseded_by IS DISTINCT FROM OLD.superseded_by THEN
        RAISE EXCEPTION 'cash position snapshot % is already superseded', OLD.snapshot_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE cash_position_snapshots
    DROP CONSTRAINT IF EXISTS cash_position_published_restrictions_known,
    DROP COLUMN IF EXISTS declared_restricted_amount,
    DROP COLUMN IF EXISTS restrictions_unknown;

DROP TABLE IF EXISTS bank_account_restriction_requests;
DROP FUNCTION IF EXISTS guard_bank_account_restriction_request();
