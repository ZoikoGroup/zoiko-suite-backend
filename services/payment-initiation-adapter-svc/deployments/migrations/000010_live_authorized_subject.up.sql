-- Tracker PY-01 (SPEC_DEVIATIONS A2): one approval pays once.
--
-- PrepareAttempt now binds every attempt to the payment its upstream approved (payer, payee, exact
-- amount, currency, date). That alone would still let a caller prepare the SAME approved payment
-- twice under a new idempotency_key and a new source_reference: both earlier guards
-- (uq_..._idempotency_key, uq_..._unresolved_source_reference) would pass. This index makes the
-- authorized subject itself unique among live attempts: per tenant, authorization source,
-- authorization id and payee. The payee is part of the key because one AP-10 authorization approves a
-- whole AP-09 proposal, paid as one instruction per payee; a treasury transfer, payroll instruction
-- or AR refund is a single payment, so for those the payee is constant.
--
-- The indexed statuses are the same unresolved-or-already-sent set as 000007. A rejection before
-- submission or a cancellation frees the subject for a genuine new attempt; so does a quarantine,
-- matching 000007 (a quarantined attempt is taken out of the send path by an operator).
--
-- Rows from before this migration with no authorization source are outside the index (empty
-- source). Existing duplicates would make the index creation fail with a generic error, so they are
-- found and named first. Row security is left on deliberately: for a migrator that cannot bypass
-- it this count may see nothing, but CREATE UNIQUE INDEX validates every physical row regardless of
-- policies, so duplicates still refuse the migration, only with Postgres's own message.
DO $$
DECLARE
    dup_count integer;
BEGIN
    SELECT count(*) INTO dup_count FROM (
        SELECT 1 FROM payment_initiation_attempts
        WHERE authorization_source <> '' AND authorization_id <> ''
          AND status IN ('PREPARED', 'SUBMITTING', 'PENDING_UNKNOWN', 'SUBMITTED')
        GROUP BY COALESCE(tenant_id::text, ''), authorization_source, authorization_id, payee_ref
        HAVING count(*) > 1) d;
    IF dup_count > 0 THEN
        RAISE EXCEPTION 'cannot apply 000010: % authorized payment(s) already have more than one live attempt; resolve them (cancel or reject the extra attempts) first', dup_count;
    END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS uq_payment_initiation_attempts_live_authorized_subject
    ON payment_initiation_attempts (COALESCE(tenant_id::text, ''), authorization_source, authorization_id, payee_ref)
    WHERE authorization_source <> '' AND authorization_id <> ''
      AND status IN ('PREPARED', 'SUBMITTING', 'PENDING_UNKNOWN', 'SUBMITTED');
