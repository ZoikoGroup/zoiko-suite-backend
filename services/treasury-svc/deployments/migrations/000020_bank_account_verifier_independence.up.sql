-- TR-12 (A7): ownership is verified by someone independent of the account's
-- creator. ZS-SVC-E-001 BNK-01 SoD: "Creator cannot approve own high-risk
-- ownership change where maker-checker applies"; negative path: "Ownership
-- changed without evidence/approval".
--
-- 1. created_by_principal_id is immutable. Migration 000006's comment said
--    000003 made it so; 000003's trigger never checked it, so a raw UPDATE
--    could blank or change the creator and defeat the check below.
-- 2. An ownership evidence row is refused when its verifier is the account's
--    creator, when the account has no recorded creator (created before
--    000003: no verifier can be shown independent of it), when the verifier
--    is blank, or when the account is not in the evidence row's tenant.
--    Re-verification is the same insert, so it is held to the same rule.
--
-- Existing evidence is not touched. FIN-CTRL-044's population reports an
-- account verified while its creator is unknown as CREATOR_UNKNOWN.
CREATE OR REPLACE FUNCTION reject_bank_account_creator_change() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.created_by_principal_id IS DISTINCT FROM OLD.created_by_principal_id THEN
        RAISE EXCEPTION 'bank account % created_by_principal_id is immutable', OLD.bank_account_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_reject_bank_account_creator_change
    BEFORE UPDATE OF created_by_principal_id ON bank_accounts
    FOR EACH ROW EXECUTE FUNCTION reject_bank_account_creator_change();

CREATE OR REPLACE FUNCTION require_independent_ownership_verifier() RETURNS TRIGGER AS $$
DECLARE
    creator TEXT;
BEGIN
    SELECT BTRIM(a.created_by_principal_id) INTO creator
      FROM bank_accounts a
     WHERE a.bank_account_id = NEW.bank_account_id AND a.tenant_id = NEW.tenant_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'ownership evidence for bank account % is not in that account''s tenant', NEW.bank_account_id
            USING ERRCODE = 'check_violation';
    END IF;
    IF BTRIM(NEW.verified_by_principal_id) = '' THEN
        RAISE EXCEPTION 'ownership evidence for bank account % names no verifier', NEW.bank_account_id
            USING ERRCODE = 'check_violation';
    END IF;
    IF creator = '' THEN
        RAISE EXCEPTION 'bank account % has no recorded creator, so its ownership cannot be independently verified', NEW.bank_account_id
            USING ERRCODE = 'check_violation';
    END IF;
    IF creator = BTRIM(NEW.verified_by_principal_id) THEN
        RAISE EXCEPTION 'bank account % cannot be verified by its creator', NEW.bank_account_id
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_require_independent_ownership_verifier
    BEFORE INSERT ON bank_account_ownership_evidence
    FOR EACH ROW EXECUTE FUNCTION require_independent_ownership_verifier();
