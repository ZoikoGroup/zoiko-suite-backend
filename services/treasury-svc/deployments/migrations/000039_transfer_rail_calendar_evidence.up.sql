-- Migration 000039: a treasury transfer records the certified bank and rail calendar its approval and its release were
-- checked against (tracker TR-15b4b; CTO directive ZS-FIN-CTO-003 Q4 "Before a certified versioned bank/rail calendar
-- exists, allow drafts only, never real dispatch ... Check at approval and dispatch"; SPEC_DEVIATIONS B54).
--
-- The calendar is banking-connector-svc's (its B19): a profile id and the profile's content digest, which together name
-- exactly the terms that decided (time zone, cut-off, value-date guarantee, closures, the pinned REF-10 holidays, the
-- window). The approval pair is written by the move into APPROVED and the release pair by the move into SUBMITTED, both
-- required there. A resubmission (RETURNED -> PENDING_APPROVAL) is a fresh maker-checker cycle: like the checker, the
-- authorizer and the payment attempt, both pairs are cleared, and its new approval and release write them again (each
-- cycle's pair stays on its treasury-transfer.approved / .submitted event). Otherwise they never change. Rows approved or
-- released before this migration keep NULL: only the moves are checked, so their history is untouched.

SET LOCAL lock_timeout = '10s';

ALTER TABLE treasury_transfers
    ADD COLUMN IF NOT EXISTS approval_rail_profile_id     VARCHAR(64),
    ADD COLUMN IF NOT EXISTS approval_rail_profile_digest VARCHAR(128),
    ADD COLUMN IF NOT EXISTS dispatch_rail_profile_id     VARCHAR(64),
    ADD COLUMN IF NOT EXISTS dispatch_rail_profile_digest VARCHAR(128);

CREATE OR REPLACE FUNCTION guard_treasury_transfer_rail() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.approval_rail_profile_id IS NOT NULL OR NEW.approval_rail_profile_digest IS NOT NULL
           OR NEW.dispatch_rail_profile_id IS NOT NULL OR NEW.dispatch_rail_profile_digest IS NOT NULL THEN
            RAISE EXCEPTION 'a transfer''s rail calendar evidence is recorded only at its approval and its release';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.status = 'PENDING_APPROVAL' AND OLD.status IS DISTINCT FROM 'PENDING_APPROVAL' THEN
        IF NEW.approval_rail_profile_id IS NOT NULL OR NEW.approval_rail_profile_digest IS NOT NULL
           OR NEW.dispatch_rail_profile_id IS NOT NULL OR NEW.dispatch_rail_profile_digest IS NOT NULL THEN
            RAISE EXCEPTION 'a transfer sent for approval carries no rail calendar of an earlier cycle'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_pending_rail_calendar_cleared';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.status = 'APPROVED' AND OLD.status IS DISTINCT FROM 'APPROVED' THEN
        IF COALESCE(btrim(NEW.approval_rail_profile_id), '') = '' OR COALESCE(btrim(NEW.approval_rail_profile_digest), '') = '' THEN
            RAISE EXCEPTION 'a transfer is approved only against a certified bank and rail calendar'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_approved_rail_calendar';
        END IF;
    ELSIF (NEW.approval_rail_profile_id, NEW.approval_rail_profile_digest)
          IS DISTINCT FROM (OLD.approval_rail_profile_id, OLD.approval_rail_profile_digest) THEN
        RAISE EXCEPTION 'a transfer''s approval rail calendar is recorded only at its approval';
    END IF;
    IF NEW.status = 'SUBMITTED' AND OLD.status IS DISTINCT FROM 'SUBMITTED' THEN
        IF COALESCE(btrim(NEW.dispatch_rail_profile_id), '') = '' OR COALESCE(btrim(NEW.dispatch_rail_profile_digest), '') = '' THEN
            RAISE EXCEPTION 'a transfer is released only against a certified bank and rail calendar'
                USING ERRCODE = 'check_violation', CONSTRAINT = 'transfer_submitted_rail_calendar';
        END IF;
    ELSIF (NEW.dispatch_rail_profile_id, NEW.dispatch_rail_profile_digest)
          IS DISTINCT FROM (OLD.dispatch_rail_profile_id, OLD.dispatch_rail_profile_digest) THEN
        RAISE EXCEPTION 'a transfer''s release rail calendar is recorded only at its release';
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guard_treasury_transfer_rail ON treasury_transfers;
CREATE TRIGGER trg_guard_treasury_transfer_rail
    BEFORE INSERT OR UPDATE ON treasury_transfers
    FOR EACH ROW EXECUTE FUNCTION guard_treasury_transfer_rail();
