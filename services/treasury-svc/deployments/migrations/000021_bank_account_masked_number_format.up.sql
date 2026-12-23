-- TR-13 (A3): the masked account number is masked. ZS-SVC-E-001 BNK-01:
-- "sensitive values are never exposed in ordinary list/log/search APIs";
-- negative path: "Sensitive account number returned in list API". While
-- tokenization is not enforced, masked_account_number was stored exactly as
-- the caller sent it, so a real number sent there was stored and returned by
-- every read.
--
-- A value written from now on, by insert or by changing it (rotation), must
-- be empty or in the masked form MaskAccountNumber produces: one or more '*'
-- followed by at most 4 characters. Rows written before this migration are
-- not checked (an unrelated update such as a suspension must still work);
-- treasury-svc masks them when it reads them.
CREATE OR REPLACE FUNCTION require_masked_account_number() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.masked_account_number <> ''
       AND (TG_OP = 'INSERT' OR NEW.masked_account_number IS DISTINCT FROM OLD.masked_account_number)
       AND NEW.masked_account_number !~ '^\*+[^*]{0,4}$' THEN
        RAISE EXCEPTION 'bank account % masked_account_number is not masked', NEW.bank_account_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_require_masked_account_number
    BEFORE INSERT OR UPDATE OF masked_account_number ON bank_accounts
    FOR EACH ROW EXECUTE FUNCTION require_masked_account_number();
