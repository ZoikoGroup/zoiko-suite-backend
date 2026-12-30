-- Migration 000028: a cross-entity transfer's maker, approver and authorizer are three different people (tracker TR-16c,
-- treasury SPEC_DEVIATIONS B38).
--
-- CTO directive ZS-FIN-CTO-002 T14: "Three distinct immutable human subjects for maker, approver, authorizer ... Enforce by
-- service plus database invariant." 000010 already refuses a checker or an authorizer equal to the maker; this adds the
-- authorizer equal to the approver.
--
-- The rule binds the write that sets (or changes) the approver or the authorizer, not every later update of the row: a
-- transfer authorized before this migration by its own approver keeps moving through settlement and the ledger steps once
-- it has been sent (the money has moved), and the service refuses to send one that has not (ExecuteTreasuryTransfer,
-- 409 authorization_not_independent). The error carries the constraint name sod_transfer_authorizer_not_approver so the
-- service maps it like its own check.
CREATE OR REPLACE FUNCTION reject_terminal_transfer_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'treasury_transfers rows are never deleted';
    END IF;
    IF OLD.status IN ('COMPLETED', 'REJECTED', 'CANCELLED') THEN
        RAISE EXCEPTION 'treasury transfer % is % and can no longer be modified', OLD.transfer_id, OLD.status;
    END IF;
    IF NEW.checker_principal_id <> '' AND NEW.checker_principal_id = NEW.maker_principal_id THEN
        RAISE EXCEPTION 'treasury transfer % checker cannot be the same principal as the maker', OLD.transfer_id;
    END IF;
    IF NEW.authorizer_principal_id <> '' AND NEW.authorizer_principal_id = NEW.maker_principal_id THEN
        RAISE EXCEPTION 'treasury transfer % authorizer cannot be the same principal as the maker', OLD.transfer_id;
    END IF;
    IF NEW.authorizer_principal_id <> '' AND NEW.authorizer_principal_id = NEW.checker_principal_id
       AND (NEW.authorizer_principal_id IS DISTINCT FROM OLD.authorizer_principal_id
            OR NEW.checker_principal_id IS DISTINCT FROM OLD.checker_principal_id) THEN
        RAISE EXCEPTION 'treasury transfer % authorizer cannot be the same principal as the approver', OLD.transfer_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'sod_transfer_authorizer_not_approver';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
