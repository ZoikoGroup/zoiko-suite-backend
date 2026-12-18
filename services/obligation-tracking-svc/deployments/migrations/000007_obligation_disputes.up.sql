-- LEG-07 dispute resolution path for contract obligations.
--
-- LEG-07 names Dispute as a command and Disputed as an obligation status, and the design rule says obligation and
-- dispute states evolve independently. The existing Dispute command (obligations.status = DISPUTED, terminal) is left
-- as it is. This adds a dispute aggregate beside it:
--
--   obligation_disputes        one row per dispute: RAISED -> UNDER_REVIEW -> RESOLVED | ESCALATED | WITHDRAWN
--                              (RAISED may also go straight to ESCALATED or WITHDRAWN; ESCALATED -> RESOLVED or
--                              WITHDRAWN). At most one open dispute per obligation. Resolution, and starting the
--                              review, need a different principal than the raiser (maker-checker, also a CHECK).
--                              An open dispute holds the obligation: no breach may be recorded, and the due sweep
--                              and the overdue lists leave it alone until the dispute is closed.
--   obligation_dispute_events  append-only history of every transition with its actor, note and evidence refs.
--
-- row_version is bumped by a trigger on every change so a caller can send expected_version on a dispute command.
BEGIN;

CREATE TABLE IF NOT EXISTS obligation_disputes (
    dispute_id            TEXT        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    obligation_id         TEXT        NOT NULL,
    legal_entity_id       TEXT        NOT NULL,
    status                TEXT        NOT NULL DEFAULT 'RAISED',
    reason                TEXT        NOT NULL,
    counterparty_position TEXT        NOT NULL DEFAULT '',
    evidence_refs         JSONB       NOT NULL DEFAULT '[]'::jsonb,
    raised_by             TEXT        NOT NULL,
    raised_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    review_started_by     TEXT,
    review_started_at     TIMESTAMPTZ,
    escalated_by          TEXT,
    escalated_at          TIMESTAMPTZ,
    escalation_reason     TEXT,
    resolved_by           TEXT,
    resolved_at           TIMESTAMPTZ,
    resolution            TEXT,
    withdrawn_by          TEXT,
    withdrawn_at          TIMESTAMPTZ,
    withdrawal_reason     TEXT,
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    row_version           BIGINT      NOT NULL DEFAULT 1,
    PRIMARY KEY (dispute_id, tenant_id),
    CONSTRAINT ck_obl_dispute_status CHECK (status IN ('RAISED','UNDER_REVIEW','ESCALATED','RESOLVED','WITHDRAWN')),
    CONSTRAINT ck_obl_dispute_reason CHECK (btrim(reason) <> ''),
    CONSTRAINT ck_obl_dispute_checker CHECK (
        (resolved_by IS NULL OR resolved_by <> raised_by) AND
        (review_started_by IS NULL OR review_started_by <> raised_by)),
    CONSTRAINT ck_obl_dispute_resolved CHECK (status <> 'RESOLVED' OR (resolved_by IS NOT NULL AND resolution IS NOT NULL AND btrim(resolution) <> ''))
);
CREATE INDEX IF NOT EXISTS idx_obl_disputes_obligation ON obligation_disputes (tenant_id, obligation_id, raised_at);
CREATE UNIQUE INDEX IF NOT EXISTS uq_obl_dispute_one_open ON obligation_disputes (tenant_id, obligation_id)
    WHERE status IN ('RAISED','UNDER_REVIEW','ESCALATED');

CREATE OR REPLACE FUNCTION obligation_disputes_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'obligation_disputes rows are never deleted';
    END IF;
    IF OLD.status IN ('RESOLVED','WITHDRAWN') THEN
        RAISE EXCEPTION 'a closed obligation dispute cannot change';
    END IF;
    IF NEW.dispute_id <> OLD.dispute_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.obligation_id <> OLD.obligation_id
       OR NEW.raised_by <> OLD.raised_by OR NEW.reason <> OLD.reason OR NEW.raised_at <> OLD.raised_at THEN
        RAISE EXCEPTION 'the facts of a raised obligation dispute cannot change';
    END IF;
    NEW.row_version = OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_obligation_disputes_guard ON obligation_disputes;
CREATE TRIGGER trg_obligation_disputes_guard BEFORE UPDATE OR DELETE ON obligation_disputes
    FOR EACH ROW EXECUTE FUNCTION obligation_disputes_guard();

CREATE TABLE IF NOT EXISTS obligation_dispute_events (
    tenant_id       TEXT        NOT NULL,
    dispute_id      TEXT        NOT NULL,
    seq             INTEGER     NOT NULL,
    obligation_id   TEXT        NOT NULL,
    from_status     TEXT        NOT NULL DEFAULT '',
    to_status       TEXT        NOT NULL,
    actor_id        TEXT        NOT NULL,
    note            TEXT        NOT NULL DEFAULT '',
    evidence_refs   JSONB       NOT NULL DEFAULT '[]'::jsonb,
    correlation_id  TEXT        NOT NULL DEFAULT '',
    occurred_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, dispute_id, seq)
);

CREATE OR REPLACE FUNCTION obligation_dispute_events_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'obligation_dispute_events is append-only';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_obligation_dispute_events_guard ON obligation_dispute_events;
CREATE TRIGGER trg_obligation_dispute_events_guard BEFORE UPDATE OR DELETE ON obligation_dispute_events
    FOR EACH ROW EXECUTE FUNCTION obligation_dispute_events_guard();

ALTER TABLE obligation_disputes ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_disputes FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_disputes_tenant_isolation ON obligation_disputes;
CREATE POLICY obligation_disputes_tenant_isolation ON obligation_disputes FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
-- The due sweep finds candidates across tenants (app.obligation_due); it must also see which ones a dispute holds.
DROP POLICY IF EXISTS obligation_disputes_due_scan ON obligation_disputes;
CREATE POLICY obligation_disputes_due_scan ON obligation_disputes FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.obligation_due', true), ''), 'false') = 'true');

ALTER TABLE obligation_dispute_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE obligation_dispute_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS obligation_dispute_events_tenant_isolation ON obligation_dispute_events;
CREATE POLICY obligation_dispute_events_tenant_isolation ON obligation_dispute_events FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
