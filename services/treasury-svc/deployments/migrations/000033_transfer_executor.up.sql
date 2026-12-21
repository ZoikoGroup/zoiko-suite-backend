-- Migration 000033: the person who releases a transfer to the bank is recorded and is none of its maker, approver or
-- authorizer (CTO directive ZS-FIN-CTO-003 Q3: "Manual distinct executor releases ... at release recheck mandates,
-- three-person separation"). Checked on the move into SUBMITTED only, so rows submitted before keep their history.
ALTER TABLE treasury_transfers ADD COLUMN submitted_by_principal_id VARCHAR(128);

CREATE FUNCTION guard_treasury_transfer_executor() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.status = 'SUBMITTED' AND OLD.status IS DISTINCT FROM 'SUBMITTED' THEN
        IF btrim(COALESCE(NEW.submitted_by_principal_id, '')) = '' THEN
            RAISE EXCEPTION 'a transfer is released by a named executor' USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_executor_named';
        END IF;
        IF NEW.submitted_by_principal_id IN (NEW.maker_principal_id, NEW.checker_principal_id, NEW.authorizer_principal_id) THEN
            RAISE EXCEPTION 'a transfer''s executor is not its maker, approver or authorizer'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_executor_independent';
        END IF;
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_treasury_transfer_executor
    BEFORE UPDATE ON treasury_transfers
    FOR EACH ROW EXECUTE FUNCTION guard_treasury_transfer_executor();
