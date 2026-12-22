-- Migration 000038: a schedule that already has recognized periods can be amended for a change in estimate; the periods
-- recognized are preserved as posted and the rest is re-spread (tracker PC-06a, CTO directive ZS-FIN-CTO-003 Q13, "qualified
-- option A").
--
-- Before this migration 000035 refused any amendment once a period was recognized. Now, for a change in estimate under the
-- straight-line policy, the approved amendment records what it preserved and which periods carry the rest, so that:
--   * the sum of the immutable recognized amounts plus the new unposted schedule equals the revised total to the cent;
--   * recognition of an eligible period computes its amount from the amendment (never from total / period_count again);
--   * a period recognized under the replaced terms during the approval (a race) stays detectable (ErrScheduleSpreadUndecided).
--
-- * change_class: why the terms change. After recognition began only ESTIMATE_CHANGE is accepted; an error correction, a
--   policy change or an unclassified change is the Controller's decision. UNSPECIFIED (the default) is what a request that
--   does not say records; it is allowed only on a schedule with nothing recognized.
-- * recognized_amount / recognized_periods / eligible_periods: written once, in the decision, when the amendment is
--   APPROVED. recognized_periods is empty and eligible_periods empty when nothing was recognized (the even spread of
--   total_amount over period_count applies, as before).
-- No row is deleted and no recognition instance is touched: the instances stay append-only.

ALTER TABLE schedule_amendments
    ADD COLUMN change_class       VARCHAR(20)   NOT NULL DEFAULT 'UNSPECIFIED'
        CONSTRAINT schedule_amendment_change_class_valid CHECK (change_class IN ('ESTIMATE_CHANGE', 'ERROR_CORRECTION', 'POLICY_CHANGE', 'UNSPECIFIED')),
    ADD COLUMN recognized_amount  NUMERIC(18,2) NOT NULL DEFAULT 0
        CONSTRAINT schedule_amendment_recognized_amount_nonneg CHECK (recognized_amount >= 0),
    ADD COLUMN recognized_periods TEXT[]        NOT NULL DEFAULT '{}',
    ADD COLUMN eligible_periods   TEXT[]        NOT NULL DEFAULT '{}';

-- The re-spread, when there is one, is internally consistent and only for a change in estimate. Every comparison is NULL-safe.
ALTER TABLE schedule_amendments
    ADD CONSTRAINT schedule_amendment_respread_shape CHECK (COALESCE(
        -- nothing recognized: nothing preserved, nothing re-spread
        (cardinality(recognized_periods) = 0 AND recognized_amount = 0 AND cardinality(eligible_periods) = 0)
        OR
        -- recognized periods preserved: an approved change in estimate with eligible periods and a positive balance to spread
        (status = 'APPROVED' AND change_class = 'ESTIMATE_CHANGE' AND cardinality(recognized_periods) > 0
            AND cardinality(eligible_periods) > 0 AND total_amount - recognized_amount > 0
            AND NOT (recognized_periods && eligible_periods)), false));

-- What was requested never changes, change_class included (000035's guard did not know the column).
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
        NEW.period_count, NEW.proposed_by_principal_id, NEW.proposed_at, NEW.change_class)
       IS DISTINCT FROM
       (OLD.amendment_id, OLD.tenant_id, OLD.legal_entity_id, OLD.schedule_kind, OLD.accrual_schedule_id, OLD.prepayment_schedule_id,
        OLD.reason, OLD.from_schedule_version, OLD.previous_total_amount, OLD.previous_period_count, OLD.total_amount,
        OLD.period_count, OLD.proposed_by_principal_id, OLD.proposed_at, OLD.change_class) THEN
        RAISE EXCEPTION 'schedule amendment %: only the decision can be recorded', OLD.amendment_id;
    END IF;
    RETURN NEW;
END $$;
