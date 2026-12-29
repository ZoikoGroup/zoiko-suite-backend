-- Refused once a position was calculated under a translation rule: dropping the columns would erase which balances
-- it excluded and what it translated at.
ALTER TABLE cash_position_snapshots NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM cash_position_snapshots WHERE translation_policy_version IS NOT NULL) THEN
        RAISE EXCEPTION '000030 down refused: cash positions record their currency translation';
    END IF;
END $$;
ALTER TABLE cash_position_snapshots FORCE ROW LEVEL SECURITY;

-- 000027's immutability rule, as it was.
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
        OR NEW.restrictions_unknown IS DISTINCT FROM OLD.restrictions_unknown
        OR NEW.declared_restricted_amount IS DISTINCT FROM OLD.declared_restricted_amount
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
    DROP CONSTRAINT IF EXISTS cash_position_published_translation_complete,
    DROP CONSTRAINT IF EXISTS cash_position_translation_has_policy,
    DROP CONSTRAINT IF EXISTS cash_position_translation_partial_listed,
    DROP CONSTRAINT IF EXISTS cash_position_translation_shape,
    DROP COLUMN IF EXISTS translation_rounding_residual,
    DROP COLUMN IF EXISTS translation_partial,
    DROP COLUMN IF EXISTS translation_exclusions,
    DROP COLUMN IF EXISTS native_bank_totals,
    DROP COLUMN IF EXISTS translation_policy_version;
