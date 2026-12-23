-- Tracker TR-08 (SPEC_DEVIATIONS A15, B41; CTO directive ZS-FIN-CTO-002 T11): a cash position counts every active
-- account of the entity, other currencies translated at REF-03's approved SPOT rate. What each line translated at is
-- on the line (account_breakdown); the position records the rule, the native totals, the balances it could not
-- translate and the rounding residual. A position that excluded a balance is partial and is never published.
ALTER TABLE cash_position_snapshots
    ADD COLUMN translation_policy_version TEXT,
    ADD COLUMN native_bank_totals JSONB NOT NULL DEFAULT '{}',
    ADD COLUMN translation_exclusions JSONB NOT NULL DEFAULT '[]',
    ADD COLUMN translation_partial BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN translation_rounding_residual NUMERIC(20, 4);

ALTER TABLE cash_position_snapshots
    ADD CONSTRAINT cash_position_translation_shape
        CHECK (jsonb_typeof(native_bank_totals) = 'object' AND jsonb_typeof(translation_exclusions) = 'array'),
    -- partial exactly when something is listed as excluded: neither can be claimed without the other.
    ADD CONSTRAINT cash_position_translation_partial_listed
        CHECK (translation_partial = (CASE WHEN jsonb_typeof(translation_exclusions) = 'array'
                                           THEN jsonb_array_length(translation_exclusions) > 0 ELSE false END)),
    -- an exclusion or a rounding residual names the rule it was made under.
    ADD CONSTRAINT cash_position_translation_has_policy
        CHECK (translation_policy_version IS NOT NULL OR (NOT translation_partial AND translation_rounding_residual IS NULL)),
    -- directive T11: "never present partial as complete".
    ADD CONSTRAINT cash_position_published_translation_complete
        CHECK (status <> 'PUBLISHED' OR NOT translation_partial);

-- 000027's immutability rule, extended to the translation record.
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
        OR NEW.translation_policy_version IS DISTINCT FROM OLD.translation_policy_version
        OR NEW.native_bank_totals IS DISTINCT FROM OLD.native_bank_totals
        OR NEW.translation_exclusions IS DISTINCT FROM OLD.translation_exclusions
        OR NEW.translation_partial IS DISTINCT FROM OLD.translation_partial
        OR NEW.translation_rounding_residual IS DISTINCT FROM OLD.translation_rounding_residual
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
