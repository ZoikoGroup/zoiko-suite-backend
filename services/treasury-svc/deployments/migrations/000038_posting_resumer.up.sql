-- Migration 000038: the posting resumer's work queue (tracker TR-05b3; CTO directive ZS-FIN-CTO-003 Q12, ZS-FIN-CTO-002
-- T8 "alert overdue correction and block close"; SPEC_DEVIATIONS B51).
--
-- A settled cross-entity transfer's journal and intercompany pair, and a return correction left pending on an outage,
-- used to wait for a person to press Execute / correct again. treasury now resumes them itself, as its own workload
-- (B50, B48). This table is the resumer's queue: one row per piece of work, kept in step with its subject by the
-- triggers below, so any writer (a request, a consumer, the resumer) keeps it right and nothing is missed.
--
--   TRANSFER_POSTING   a settled cross-entity transfer not yet COMPLETED (SUBMITTED, LEDGER_POSTED or
--                      INTERCOMPANY_PAIRED). due_since is when treasury recorded its settlement (a settlement reported
--                      late is not overdue before treasury could act on it; one recorded before this migration counts
--                      from its settlement); it is alerted once when it stays outstanding past
--                      TREASURY_POSTING_OVERDUE_AFTER.
--   RETURN_CORRECTION  a return CORRECTION_PENDING. PENDING while its reason is an outage (retried), WAITING while it
--                      needs a person (period closed, mapping missing, a refusal: never retried by the resumer).
--                      accountable_actor is the person whose correction it retries.
--
-- The row is operational, not material: the facts stay on the transfer and the return and in their events. A lease
-- (lease_owner, lease_expires_at) lets one resumer instance work a row at a time; a nudge (settlement, leg evidence, a
-- person's attempt) makes it due at once. Nothing reads this table to authorize anything.
CREATE TABLE treasury_posting_work (
    tenant_id           VARCHAR(255) NOT NULL,
    kind                VARCHAR(20)  NOT NULL,
    subject_id          UUID         NOT NULL,
    transfer_id         UUID         NOT NULL REFERENCES treasury_transfers (transfer_id),
    state               VARCHAR(8)   NOT NULL DEFAULT 'PENDING',
    due_since           TIMESTAMPTZ  NOT NULL,
    next_attempt_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    attempts            INT          NOT NULL DEFAULT 0,
    lease_owner         TEXT,
    lease_expires_at    TIMESTAMPTZ,
    claimed_at          TIMESTAMPTZ,
    nudged_at           TIMESTAMPTZ,
    last_attempt_at     TIMESTAMPTZ,
    last_outcome        VARCHAR(64)  NOT NULL DEFAULT '',
    last_detail         TEXT         NOT NULL DEFAULT '',
    accountable_actor   VARCHAR(128),
    overdue_alerted_at  TIMESTAMPTZ,
    created_at          TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ  NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, kind, subject_id),
    CONSTRAINT posting_work_kind_known CHECK (kind IN ('TRANSFER_POSTING', 'RETURN_CORRECTION')),
    CONSTRAINT posting_work_state_known CHECK (state IN ('PENDING', 'WAITING', 'DONE')),
    -- A transfer's posting is the transfer; only a return correction waits for a person.
    CONSTRAINT posting_work_subject CHECK (
        (kind = 'TRANSFER_POSTING' AND subject_id = transfer_id AND state <> 'WAITING') OR kind = 'RETURN_CORRECTION'),
    CONSTRAINT posting_work_attempts CHECK (attempts >= 0),
    CONSTRAINT posting_work_lease CHECK (
        (lease_owner IS NULL) = (lease_expires_at IS NULL) AND (lease_owner IS NULL) = (claimed_at IS NULL)
        AND (lease_owner IS NULL OR btrim(lease_owner) <> '')),
    -- A retried correction acts for a person, never for another system actor.
    CONSTRAINT posting_work_accountable CHECK (
        accountable_actor IS NULL
        OR (kind = 'RETURN_CORRECTION' AND btrim(accountable_actor) <> '' AND accountable_actor NOT LIKE 'system:%')),
    CONSTRAINT posting_work_overdue_transfers CHECK (overdue_alerted_at IS NULL OR kind = 'TRANSFER_POSTING')
);

CREATE INDEX idx_posting_work_due ON treasury_posting_work (next_attempt_at) WHERE state = 'PENDING';
CREATE INDEX idx_posting_work_overdue ON treasury_posting_work (due_since)
    WHERE kind = 'TRANSFER_POSTING' AND state <> 'DONE' AND overdue_alerted_at IS NULL;

-- Who is accountable for a return's latest correction attempt, kept apart from who made it (Q12: "persist verifier/
-- accountable actor separately from service principal"). A person's attempt: that person. The resumer's attempt
-- (correction_attempted_by system:...): the person whose correction it retried, never blank.
ALTER TABLE treasury_transfer_returns NO FORCE ROW LEVEL SECURITY;
ALTER TABLE treasury_transfers NO FORCE ROW LEVEL SECURITY;

ALTER TABLE treasury_transfer_returns
    ADD COLUMN correction_accountable_by VARCHAR(128),
    ADD CONSTRAINT transfer_return_correction_accountable CHECK (
        (correction_accountable_by IS NULL
         OR (btrim(correction_accountable_by) <> '' AND correction_accountable_by NOT LIKE 'system:%'
             AND correction_attempted_by IS NOT NULL
             AND (correction_attempted_by LIKE 'system:%' OR correction_attempted_by = correction_accountable_by)))
        AND (correction_attempted_by IS NULL OR correction_attempted_by NOT LIKE 'system:%' OR correction_accountable_by IS NOT NULL));

-- A return pending before this migration was last attempted by a person: that person is accountable for it.
UPDATE treasury_transfer_returns SET correction_accountable_by = correction_attempted_by
 WHERE status = 'CORRECTION_PENDING' AND correction_attempted_by IS NOT NULL;

-- The reasons the resumer retries: the other service, the period service or treasury's workload envelope did not
-- answer. Everything else needs a person. Kept equal to domain.ReturnPendingRetryable (a test compares them).
CREATE FUNCTION treasury_return_reason_retryable(reason TEXT) RETURNS BOOLEAN AS $$
    SELECT COALESCE(reason IN ('GL_UNAVAILABLE', 'IC_UNAVAILABLE', 'PERIOD_UNAVAILABLE', 'WORKLOAD_IDENTITY_UNAVAILABLE'), false)
$$ LANGUAGE sql IMMUTABLE;

-- A transfer's posting is outstanding while it is settled, cross-entity and not yet COMPLETED. Kept equal to
-- domain.PostingOutstanding (a test compares them).
CREATE FUNCTION treasury_transfer_posting_outstanding(cross_entity BOOLEAN, settled_at TIMESTAMPTZ, status TEXT) RETURNS BOOLEAN AS $$
    SELECT COALESCE(cross_entity AND settled_at IS NOT NULL AND status IN ('SUBMITTED', 'LEDGER_POSTED', 'INTERCOMPANY_PAIRED'), false)
$$ LANGUAGE sql IMMUTABLE;

-- Work outstanding before this migration (before row security is forced on the new table, so every tenant's is seen).
INSERT INTO treasury_posting_work (tenant_id, kind, subject_id, transfer_id, due_since)
SELECT tenant_id, 'TRANSFER_POSTING', transfer_id, transfer_id, settled_at
  FROM treasury_transfers
 WHERE treasury_transfer_posting_outstanding(is_cross_entity, settled_at, status);

INSERT INTO treasury_posting_work (tenant_id, kind, subject_id, transfer_id, state, due_since, accountable_actor)
SELECT tenant_id, 'RETURN_CORRECTION', return_id, transfer_id,
       CASE WHEN treasury_return_reason_retryable(correction_pending_reason) THEN 'PENDING' ELSE 'WAITING' END,
       COALESCE(correction_attempted_at, updated_at), correction_accountable_by
  FROM treasury_transfer_returns
 WHERE status = 'CORRECTION_PENDING';

ALTER TABLE treasury_transfers FORCE ROW LEVEL SECURITY;
ALTER TABLE treasury_transfer_returns FORCE ROW LEVEL SECURITY;

-- The queue's own rules, for any writer: never deleted (a finished row is DONE), its subject never changes, and the
-- overdue alert is written once (cleared only when finished work becomes outstanding again, with a new due_since).
CREATE FUNCTION guard_treasury_posting_work() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'treasury_posting_work rows are never deleted';
    END IF;
    IF (NEW.tenant_id, NEW.kind, NEW.subject_id, NEW.transfer_id, NEW.created_at)
       IS DISTINCT FROM (OLD.tenant_id, OLD.kind, OLD.subject_id, OLD.transfer_id, OLD.created_at) THEN
        RAISE EXCEPTION 'a posting work row''s subject never changes';
    END IF;
    IF OLD.overdue_alerted_at IS NOT NULL AND NEW.overdue_alerted_at IS DISTINCT FROM OLD.overdue_alerted_at
       AND NOT (NEW.overdue_alerted_at IS NULL AND OLD.state = 'DONE' AND NEW.due_since IS DISTINCT FROM OLD.due_since) THEN
        RAISE EXCEPTION 'posting work % was alerted overdue at % and that is not rewritten', OLD.subject_id, OLD.overdue_alerted_at;
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_treasury_posting_work
    BEFORE UPDATE OR DELETE ON treasury_posting_work
    FOR EACH ROW EXECUTE FUNCTION guard_treasury_posting_work();

-- A transfer: outstanding while settled, cross-entity and not yet COMPLETED. Settlement makes it due at once (the
-- settlement trigger); finished work that becomes outstanding again (a resubmitted payment settles) starts afresh.
CREATE FUNCTION sync_transfer_posting_work() RETURNS TRIGGER AS $$
BEGIN
    IF treasury_transfer_posting_outstanding(NEW.is_cross_entity, NEW.settled_at, NEW.status) THEN
        INSERT INTO treasury_posting_work AS w (tenant_id, kind, subject_id, transfer_id, due_since)
        VALUES (NEW.tenant_id, 'TRANSFER_POSTING', NEW.transfer_id, NEW.transfer_id, now())
        ON CONFLICT (tenant_id, kind, subject_id) DO UPDATE SET
            state = 'PENDING',
            due_since = CASE WHEN w.state = 'DONE' THEN EXCLUDED.due_since ELSE w.due_since END,
            overdue_alerted_at = CASE WHEN w.state = 'DONE' THEN NULL ELSE w.overdue_alerted_at END,
            attempts = CASE WHEN w.state = 'DONE' THEN 0 ELSE w.attempts END,
            next_attempt_at = CASE WHEN w.state = 'DONE' OR OLD.settled_at IS DISTINCT FROM NEW.settled_at
                                   THEN now() ELSE w.next_attempt_at END,
            nudged_at = CASE WHEN OLD.settled_at IS DISTINCT FROM NEW.settled_at THEN now() ELSE w.nudged_at END;
    ELSE
        UPDATE treasury_posting_work SET state = 'DONE'
         WHERE tenant_id = NEW.tenant_id AND kind = 'TRANSFER_POSTING' AND subject_id = NEW.transfer_id AND state <> 'DONE';
    END IF;
    RETURN NULL;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_sync_transfer_posting_work
    AFTER UPDATE OF status, settled_at ON treasury_transfers
    FOR EACH ROW
    WHEN (OLD.status IS DISTINCT FROM NEW.status OR OLD.settled_at IS DISTINCT FROM NEW.settled_at)
    EXECUTE FUNCTION sync_transfer_posting_work();

-- A leg's bank evidence arriving may be what the journal was held for (TR-05c3): the transfer is due at once.
CREATE FUNCTION nudge_transfer_posting_work() RETURNS TRIGGER AS $$
BEGIN
    UPDATE treasury_posting_work SET next_attempt_at = now(), nudged_at = now()
     WHERE tenant_id = NEW.tenant_id AND kind = 'TRANSFER_POSTING' AND subject_id = NEW.transfer_id AND state = 'PENDING';
    RETURN NULL;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_nudge_transfer_posting_work
    AFTER INSERT ON treasury_transfer_leg_evidence
    FOR EACH ROW EXECUTE FUNCTION nudge_transfer_posting_work();

-- A return: retried while CORRECTION_PENDING on a retryable reason, waiting for a person on any other, finished
-- otherwise. A person's attempt (anyone but system:...) names the accountable person and starts the retries afresh.
CREATE FUNCTION sync_return_posting_work() RETURNS TRIGGER AS $$
DECLARE
    person_attempted BOOLEAN := NEW.correction_attempts IS DISTINCT FROM OLD.correction_attempts
                                AND NEW.correction_attempted_by NOT LIKE 'system:%';
    accountable VARCHAR(128) := NEW.correction_accountable_by;
    next_state TEXT;
BEGIN
    IF person_attempted THEN
        -- A writer that predates correction_accountable_by (a rolling deploy) still names the person who attempted.
        accountable := COALESCE(NEW.correction_accountable_by, NEW.correction_attempted_by);
    END IF;
    IF NEW.status = 'CORRECTION_PENDING' THEN
        next_state := CASE WHEN treasury_return_reason_retryable(NEW.correction_pending_reason) THEN 'PENDING' ELSE 'WAITING' END;
        INSERT INTO treasury_posting_work AS w (tenant_id, kind, subject_id, transfer_id, state, due_since, accountable_actor)
        VALUES (NEW.tenant_id, 'RETURN_CORRECTION', NEW.return_id, NEW.transfer_id, next_state, now(), accountable)
        ON CONFLICT (tenant_id, kind, subject_id) DO UPDATE SET
            state = EXCLUDED.state,
            accountable_actor = COALESCE(EXCLUDED.accountable_actor, w.accountable_actor),
            due_since = CASE WHEN w.state = 'DONE' THEN EXCLUDED.due_since ELSE w.due_since END,
            attempts = CASE WHEN person_attempted OR w.state = 'DONE' THEN 0 ELSE w.attempts END,
            next_attempt_at = CASE WHEN person_attempted OR w.state <> 'PENDING' THEN now() ELSE w.next_attempt_at END,
            nudged_at = CASE WHEN person_attempted THEN now() ELSE w.nudged_at END;
    ELSE
        UPDATE treasury_posting_work SET state = 'DONE'
         WHERE tenant_id = NEW.tenant_id AND kind = 'RETURN_CORRECTION' AND subject_id = NEW.return_id AND state <> 'DONE';
    END IF;
    RETURN NULL;
END $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_sync_return_posting_work
    AFTER UPDATE OF status, correction_pending_reason, correction_attempts ON treasury_transfer_returns
    FOR EACH ROW
    WHEN (OLD.status IS DISTINCT FROM NEW.status
          OR OLD.correction_pending_reason IS DISTINCT FROM NEW.correction_pending_reason
          OR OLD.correction_attempts IS DISTINCT FROM NEW.correction_attempts)
    EXECUTE FUNCTION sync_return_posting_work();

ALTER TABLE treasury_posting_work ENABLE ROW LEVEL SECURITY;
ALTER TABLE treasury_posting_work FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON treasury_posting_work
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
-- The resumer crosses tenants only to FIND due and overdue work; it claims, works and finishes each row in a
-- transaction scoped to that row's tenant. It names itself through app.treasury_posting_scan and is admitted for
-- SELECT only.
CREATE POLICY posting_work_scan ON treasury_posting_work FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.treasury_posting_scan', true), ''), 'false') = 'true');
