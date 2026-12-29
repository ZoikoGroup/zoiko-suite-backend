-- Down for 000038. Refused once a re-spread was approved: the recognized periods, the preserved amount and the eligible
-- periods are the evidence of a version, and 000035's single-amount model cannot represent it. (schedule_amendments is
-- append-only under FORCE RLS, so the check runs with row security off, as 000035's down does.)
DO $$
DECLARE
    n BIGINT;
BEGIN
    ALTER TABLE schedule_amendments NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO n FROM schedule_amendments WHERE cardinality(recognized_periods) > 0;
    ALTER TABLE schedule_amendments FORCE ROW LEVEL SECURITY;
    IF n > 0 THEN
        RAISE EXCEPTION 'cannot roll back 000038: % approved re-spread(s) are recorded', n;
    END IF;
END $$;

CREATE OR REPLACE FUNCTION guard_schedule_amendment_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'schedule_amendments is append-only: DELETE is not permitted';
    END IF;
    IF OLD.status <> 'PENDING_APPROVAL' THEN
        RAISE EXCEPTION 'schedule amendment % is already %', OLD.amendment_id, OLD.status;
    END IF;
    IF (NEW.amendment_id, NEW.tenant_id, NEW.legal_entity_id, NEW.schedule_kind, NEW.accrual_schedule_id, NEW.prepayment_schedule_id,
        NEW.reason, NEW.from_schedule_version, NEW.previous_total_amount, NEW.previous_period_count, NEW.total_amount,
        NEW.period_count, NEW.proposed_by_principal_id, NEW.proposed_at)
       IS DISTINCT FROM
       (OLD.amendment_id, OLD.tenant_id, OLD.legal_entity_id, OLD.schedule_kind, OLD.accrual_schedule_id, OLD.prepayment_schedule_id,
        OLD.reason, OLD.from_schedule_version, OLD.previous_total_amount, OLD.previous_period_count, OLD.total_amount,
        OLD.period_count, OLD.proposed_by_principal_id, OLD.proposed_at) THEN
        RAISE EXCEPTION 'schedule amendment %: only the decision can be recorded', OLD.amendment_id;
    END IF;
    RETURN NEW;
END $$;

ALTER TABLE schedule_amendments
    DROP CONSTRAINT schedule_amendment_respread_shape,
    DROP COLUMN eligible_periods,
    DROP COLUMN recognized_periods,
    DROP COLUMN recognized_amount,
    DROP COLUMN change_class;
