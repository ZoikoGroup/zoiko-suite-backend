-- TR-11 (A2): a bank account becomes ACTIVE only with ownership evidence.
-- ZS-SVC-E-001 BNK-01 state model: "Draft → PendingVerification → Active →
-- Suspended → Closed; ownership verification state is orthogonal and
-- versioned". Its failure line: "Unverified or suspended account blocks
-- protected outbound use"; negative path: "Unverified account used for
-- payment". Migration 000003 kept every new account ACTIVE at creation;
-- RegisterBankAccount now creates PENDING_VERIFICATION, and
-- VerifyBankAccountOwnership activates it.
--
-- The database refuses an account that enters ACTIVE, by insert or from
-- DRAFT/PENDING_VERIFICATION, without a current (non-superseded) ownership
-- evidence row. Reactivation from SUSPENDED and accounts already ACTIVE are
-- not checked: accounts created ACTIVE before TR-11 keep their status.
CREATE OR REPLACE FUNCTION require_ownership_evidence_for_activation() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.account_status = 'ACTIVE'
       AND (TG_OP = 'INSERT' OR OLD.account_status IN ('DRAFT', 'PENDING_VERIFICATION')) THEN
        IF NOT EXISTS (
            SELECT 1 FROM bank_account_ownership_evidence e
            WHERE e.tenant_id = NEW.tenant_id AND e.bank_account_id = NEW.bank_account_id AND e.superseded_by IS NULL
        ) THEN
            RAISE EXCEPTION 'bank account % cannot become ACTIVE without ownership evidence', NEW.bank_account_id
                USING ERRCODE = 'check_violation';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_require_ownership_evidence_for_activation
    BEFORE INSERT OR UPDATE OF account_status ON bank_accounts
    FOR EACH ROW EXECUTE FUNCTION require_ownership_evidence_for_activation();
