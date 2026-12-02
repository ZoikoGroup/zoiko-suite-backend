-- Migration: 000024_bank_match_groups.up.sql
--
-- BR-03a (SPEC_DEVIATIONS A2). Banking spec §5: BNK-05 owns BankMatchGroup, "exact/partial/manual match and
-- evidence"; ZS-CONTROL-001 MatchResult: "match_id, side-A refs, side-B refs, match rule, ... differences, result".
-- Until now a match was a few columns on one statement line, so a journal could be claimed by two lines, an unmatch
-- followed by a re-match overwrote the first match, and a match had no identity of its own.
--
-- bank_match_groups           one match: its bank side (statement lines) and book side (journals or BNK-04
--                             canonical transactions), each with an explicit amount, how it was made, who
--                             proposed and decided it, and its lifecycle:
--                               PROPOSED -> CONFIRMED | REJECTED ; CONFIRMED -> REVERSED (an unmatch).
--                             Rows are never deleted and their facts never change.
-- bank_match_group_bank_items / bank_match_group_book_items
--                             the two sides. `active` is true while the group is PROPOSED or CONFIRMED and is
--                             switched off by trigger when it is rejected or reversed. Exclusivity is enforced by
--                             the database: a statement line, and a journal or transaction, is in at most one
--                             active group (a pending proposal reserves it too).
--
-- Existing matches are back-filled (backfill_bank_match_groups(), idempotent): MATCHED lines become CONFIRMED groups,
-- PENDING_CONFIRMATION lines PROPOSED groups, and lines unmatched earlier (EXCEPTION with the old match columns still
-- set) REVERSED groups, so that history is kept. Report only (user decision 2026-12-02): a journal or transaction
-- the existing data already gives to two active lines is back-filled for both, the later one flagged
-- legacy_issue = 'double_claim' (and its book item excluded from the uniqueness index), never re-opened here; a
-- matched line with no counterpart recorded is flagged 'no_counterpart_recorded'. Both are listed by
-- deployments/reports/br03a_match_group_legacy_issues.sql (runbook docs/runbooks/br03a-match-group-review.md).
--
-- The back-fill reads every tenant's rows, so it runs with row_security off: a role subject to RLS gets an error
-- instead of silently back-filling nothing (migrations run as the migration role, as for 000021).

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE bank_match_groups (
    match_group_id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id                UUID NOT NULL,
    legal_entity_id          UUID NOT NULL,
    bank_account_id          UUID NOT NULL,
    status                   VARCHAR(16) NOT NULL,
    method                   VARCHAR(16) NOT NULL,
    book_ref_type            VARCHAR(16) NOT NULL,
    currency                 VARCHAR(3) NOT NULL,
    bank_total               NUMERIC NOT NULL,
    book_total               NUMERIC NOT NULL,
    difference               NUMERIC NOT NULL,
    proposed_by_principal_id VARCHAR(255) NOT NULL,
    proposed_at              TIMESTAMPTZ NOT NULL,
    decided_by_principal_id  VARCHAR(255),
    decided_at               TIMESTAMPTZ,
    decision_reason          TEXT,
    reversed_by_principal_id VARCHAR(255),
    reversed_at              TIMESTAMPTZ,
    reversal_reason          TEXT,
    source                   VARCHAR(16) NOT NULL DEFAULT 'live',
    legacy_issue             VARCHAR(32),
    correlation_id           VARCHAR(255),
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT bank_match_groups_status CHECK (status IN ('PROPOSED', 'CONFIRMED', 'REJECTED', 'REVERSED')),
    -- DIRECT: matched in one step (the legacy direct route and automatic matching); MAKER_CHECKER: proposed by one
    -- principal, decided by another; LEGACY: back-filled from the line columns.
    CONSTRAINT bank_match_groups_method CHECK (method IN ('DIRECT', 'MAKER_CHECKER', 'LEGACY')),
    CONSTRAINT bank_match_groups_ref_type CHECK (book_ref_type IN ('JOURNAL', 'CANONICAL_TXN', 'NONE')),
    CONSTRAINT bank_match_groups_source CHECK (source IN ('live', 'legacy-backfill')),
    CONSTRAINT bank_match_groups_legacy_issue CHECK (
        legacy_issue IS NULL OR (source = 'legacy-backfill' AND legacy_issue IN ('double_claim', 'no_counterpart_recorded'))),
    CONSTRAINT bank_match_groups_ref_type_none CHECK ((book_ref_type = 'NONE') = (legacy_issue IS NOT DISTINCT FROM 'no_counterpart_recorded')),
    CONSTRAINT bank_match_groups_money CHECK (
        scale(bank_total) <= 12 AND abs(bank_total) < 1e26 AND scale(book_total) <= 12 AND abs(book_total) < 1e26),
    -- BR-03a matches are exact (ZS-CONTROL-001 §10 "Manual match ... cannot hide amount difference"); a partial
    -- match needs an approved tolerance (BR-03c, after BR-10).
    CONSTRAINT bank_match_groups_exact CHECK (
        difference = bank_total - book_total AND (difference = 0 OR legacy_issue = 'no_counterpart_recorded')),
    CONSTRAINT bank_match_groups_decision CHECK (
        (status = 'PROPOSED') = (decided_by_principal_id IS NULL AND decided_at IS NULL)),
    CONSTRAINT bank_match_groups_reasons CHECK (
        (status <> 'REJECTED' OR length(btrim(decision_reason)) > 0)
        AND ((status = 'REVERSED') = (reversed_by_principal_id IS NOT NULL AND reversed_at IS NOT NULL
                                      AND length(btrim(reversal_reason)) > 0))),
    -- Maker-checker: whoever proposed can't be the one who decides.
    CONSTRAINT bank_match_groups_maker_checker CHECK (
        method <> 'MAKER_CHECKER' OR status = 'PROPOSED' OR decided_by_principal_id <> proposed_by_principal_id)
);

CREATE INDEX idx_bank_match_groups_account ON bank_match_groups (tenant_id, bank_account_id, status);
CREATE INDEX idx_bank_match_groups_legacy_issue ON bank_match_groups (tenant_id, legacy_issue) WHERE legacy_issue IS NOT NULL;

CREATE TABLE bank_match_group_bank_items (
    match_group_id    UUID NOT NULL REFERENCES bank_match_groups (match_group_id),
    tenant_id         UUID NOT NULL,
    statement_line_id UUID NOT NULL REFERENCES statement_lines (statement_line_id),
    amount            NUMERIC NOT NULL,
    active            BOOLEAN NOT NULL,
    PRIMARY KEY (match_group_id, statement_line_id)
);
-- A statement line is in at most one active group.
CREATE UNIQUE INDEX uq_bank_match_line_active ON bank_match_group_bank_items (tenant_id, statement_line_id) WHERE active;
CREATE INDEX idx_bank_match_bank_items_line ON bank_match_group_bank_items (tenant_id, statement_line_id);

CREATE TABLE bank_match_group_book_items (
    match_group_id      UUID NOT NULL REFERENCES bank_match_groups (match_group_id),
    tenant_id           UUID NOT NULL,
    ref_type            VARCHAR(16) NOT NULL,
    ref_id              VARCHAR(64) NOT NULL,
    amount              NUMERIC NOT NULL,
    active              BOOLEAN NOT NULL,
    legacy_double_claim BOOLEAN NOT NULL DEFAULT false,
    PRIMARY KEY (match_group_id, ref_type, ref_id),
    CONSTRAINT bank_match_book_items_ref_type CHECK (ref_type IN ('JOURNAL', 'CANONICAL_TXN')),
    CONSTRAINT bank_match_book_items_journal_id CHECK (ref_type <> 'JOURNAL' OR ref_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')
);
-- A journal or transaction is in at most one active group (no double claim). Back-filled double claims are
-- excluded so the existing data can be recorded as it is; the service refuses any new claim while one is active.
CREATE UNIQUE INDEX uq_bank_match_ref_active ON bank_match_group_book_items (tenant_id, ref_type, ref_id)
    WHERE active AND NOT legacy_double_claim;
CREATE INDEX idx_bank_match_book_items_ref ON bank_match_group_book_items (tenant_id, ref_type, ref_id);

ALTER TABLE bank_match_groups ENABLE ROW LEVEL SECURITY;
ALTER TABLE bank_match_groups FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON bank_match_groups FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);
ALTER TABLE bank_match_group_bank_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE bank_match_group_bank_items FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON bank_match_group_bank_items FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);
ALTER TABLE bank_match_group_book_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE bank_match_group_book_items FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON bank_match_group_book_items FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

-- Groups: never deleted; facts immutable; only forward transitions.
CREATE OR REPLACE FUNCTION guard_bank_match_group() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'bank_match_groups are never deleted; reject or reverse them';
    END IF;
    IF (NEW.match_group_id, NEW.tenant_id, NEW.legal_entity_id, NEW.bank_account_id, NEW.method, NEW.book_ref_type,
        NEW.currency, NEW.bank_total, NEW.book_total, NEW.difference, NEW.proposed_by_principal_id, NEW.proposed_at,
        NEW.source, NEW.legacy_issue, NEW.correlation_id, NEW.created_at)
       IS DISTINCT FROM
       (OLD.match_group_id, OLD.tenant_id, OLD.legal_entity_id, OLD.bank_account_id, OLD.method, OLD.book_ref_type,
        OLD.currency, OLD.bank_total, OLD.book_total, OLD.difference, OLD.proposed_by_principal_id, OLD.proposed_at,
        OLD.source, OLD.legacy_issue, OLD.correlation_id, OLD.created_at) THEN
        RAISE EXCEPTION 'bank_match_groups facts are immutable';
    END IF;
    IF NOT ((OLD.status = 'PROPOSED' AND NEW.status IN ('CONFIRMED', 'REJECTED'))
            OR (OLD.status = 'CONFIRMED' AND NEW.status = 'REVERSED')) THEN
        RAISE EXCEPTION 'bank_match_groups status % -> % is not allowed', OLD.status, NEW.status;
    END IF;
    IF OLD.status = 'CONFIRMED' AND (NEW.decided_by_principal_id, NEW.decided_at, NEW.decision_reason)
        IS DISTINCT FROM (OLD.decided_by_principal_id, OLD.decided_at, OLD.decision_reason) THEN
        RAISE EXCEPTION 'a confirmed match''s decision is immutable';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER trg_guard_bank_match_group BEFORE UPDATE OR DELETE ON bank_match_groups
    FOR EACH ROW EXECUTE FUNCTION guard_bank_match_group();

-- A rejected or reversed group releases its lines and counterparts.
CREATE OR REPLACE FUNCTION release_bank_match_group() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE bank_match_group_bank_items SET active = false WHERE match_group_id = NEW.match_group_id AND active;
    UPDATE bank_match_group_book_items SET active = false WHERE match_group_id = NEW.match_group_id AND active;
    RETURN NEW;
END $$;
CREATE TRIGGER trg_release_bank_match_group AFTER UPDATE OF status ON bank_match_groups
    FOR EACH ROW WHEN (NEW.status IN ('REJECTED', 'REVERSED')) EXECUTE FUNCTION release_bank_match_group();

-- Items: inserted active exactly when their group is live; afterwards only ever released, never deleted or edited.
CREATE OR REPLACE FUNCTION guard_bank_match_item() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    parent_status VARCHAR(16);
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% rows are never deleted', TG_TABLE_NAME;
    END IF;
    SELECT status INTO parent_status FROM bank_match_groups WHERE match_group_id = NEW.match_group_id;
    IF TG_OP = 'INSERT' THEN
        IF NEW.active <> (parent_status IN ('PROPOSED', 'CONFIRMED')) THEN
            RAISE EXCEPTION '% row must be active exactly while its group is live', TG_TABLE_NAME;
        END IF;
        RETURN NEW;
    END IF;
    IF (to_jsonb(NEW) - 'active') IS DISTINCT FROM (to_jsonb(OLD) - 'active') THEN
        RAISE EXCEPTION '% rows are immutable', TG_TABLE_NAME;
    END IF;
    IF NEW.active AND NOT OLD.active THEN
        RAISE EXCEPTION '% rows are never re-activated; propose a new group', TG_TABLE_NAME;
    END IF;
    IF NOT NEW.active AND parent_status IN ('PROPOSED', 'CONFIRMED') THEN
        RAISE EXCEPTION '% rows are released only with their group', TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER trg_guard_bank_match_bank_item BEFORE INSERT OR UPDATE OR DELETE ON bank_match_group_bank_items
    FOR EACH ROW EXECUTE FUNCTION guard_bank_match_item();
CREATE TRIGGER trg_guard_bank_match_book_item BEFORE INSERT OR UPDATE OR DELETE ON bank_match_group_book_items
    FOR EACH ROW EXECUTE FUNCTION guard_bank_match_item();

-- Back-fill (idempotent: a line that already has any group is skipped).
CREATE OR REPLACE FUNCTION backfill_bank_match_groups() RETURNS void LANGUAGE plpgsql SET row_security = off AS $$
BEGIN
    CREATE TEMP TABLE bf_lines ON COMMIT DROP AS
    SELECT gen_random_uuid() AS match_group_id, sl.statement_line_id, sl.tenant_id, sl.legal_entity_id,
           sl.bank_account_id, sl.amount, sl.currency_code, sl.correlation_id,
           CASE sl.status WHEN 'MATCHED' THEN 'CONFIRMED' ELSE 'PROPOSED' END AS status,
           COALESCE(sl.proposed_by_principal_id, sl.matched_by_principal_id, 'legacy-unknown') AS proposed_by,
           COALESCE(sl.proposed_at, sl.matched_at, now()) AS proposed_at,
           CASE WHEN sl.status = 'MATCHED' THEN COALESCE(sl.matched_by_principal_id, 'legacy-unknown') END AS decided_by,
           CASE WHEN sl.status = 'MATCHED' THEN COALESCE(sl.matched_at, now()) END AS decided_at,
           CASE WHEN sl.status = 'MATCHED' THEN sl.matched_journal_id ELSE sl.proposed_journal_id END AS journal_id,
           CASE WHEN sl.status = 'MATCHED' THEN sl.matched_transaction_id ELSE sl.proposed_transaction_id END AS txn_id,
           NULL::varchar AS reversed_by, NULL::timestamptz AS reversed_at, NULL::text AS reversal_reason
    FROM statement_lines sl
    WHERE sl.status IN ('MATCHED', 'PENDING_CONFIRMATION')
      AND NOT EXISTS (SELECT 1 FROM bank_match_group_bank_items b WHERE b.statement_line_id = sl.statement_line_id)
    UNION ALL
    -- Unmatched earlier: UnmatchWithReason kept the old match columns as the record of the bad match.
    SELECT gen_random_uuid(), sl.statement_line_id, sl.tenant_id, sl.legal_entity_id, sl.bank_account_id, sl.amount,
           sl.currency_code, sl.correlation_id, 'REVERSED',
           COALESCE(sl.matched_by_principal_id, 'legacy-unknown'), COALESCE(sl.matched_at, now()),
           COALESCE(sl.matched_by_principal_id, 'legacy-unknown'), COALESCE(sl.matched_at, now()),
           sl.matched_journal_id, sl.matched_transaction_id,
           COALESCE(sl.flagged_by_principal_id, 'legacy-unknown'), COALESCE(sl.flagged_at, now()),
           COALESCE(NULLIF(btrim(sl.exception_reason), ''), 'unmatched before BR-03a; no reason recorded')
    FROM statement_lines sl
    WHERE sl.status NOT IN ('MATCHED', 'PENDING_CONFIRMATION')
      AND (sl.matched_journal_id IS NOT NULL OR sl.matched_transaction_id IS NOT NULL
           OR (sl.status = 'EXCEPTION' AND EXISTS (SELECT 1 FROM statement_line_matched_journals m
                                                   WHERE m.statement_line_id = sl.statement_line_id)))
      AND NOT EXISTS (SELECT 1 FROM bank_match_group_bank_items b WHERE b.statement_line_id = sl.statement_line_id);

    -- Book side: a many-to-one allocation's journals, else the scalar journal, else the canonical transaction.
    CREATE TEMP TABLE bf_refs ON COMMIT DROP AS
    SELECT b.match_group_id, b.tenant_id, 'JOURNAL'::varchar AS ref_type, m.journal_id::text AS ref_id,
           COALESCE(m.net_amount, m.net_amount_cents / 100.0) AS amount
    FROM bf_lines b JOIN statement_line_matched_journals m ON m.statement_line_id = b.statement_line_id
    WHERE b.journal_id IS NULL AND b.txn_id IS NULL
    UNION ALL
    SELECT match_group_id, tenant_id, 'JOURNAL', journal_id::text, amount FROM bf_lines WHERE journal_id IS NOT NULL
    UNION ALL
    SELECT match_group_id, tenant_id, 'CANONICAL_TXN', txn_id, amount FROM bf_lines
    WHERE journal_id IS NULL AND txn_id IS NOT NULL;

    -- The same counterpart in two active groups: the confirmed one (then the earliest) keeps it, the others are
    -- flagged and reported, never re-opened here.
    CREATE TEMP TABLE bf_rank ON COMMIT DROP AS
    SELECT r.match_group_id, r.ref_type, r.ref_id,
           (row_number() OVER (PARTITION BY r.tenant_id, r.ref_type, r.ref_id
                               ORDER BY (l.status = 'CONFIRMED') DESC, COALESCE(l.decided_at, l.proposed_at),
                                        l.statement_line_id) > 1
            OR EXISTS (SELECT 1 FROM bank_match_group_book_items x
                       WHERE x.tenant_id = r.tenant_id AND x.ref_type = r.ref_type AND x.ref_id = r.ref_id AND x.active)
           ) AS double_claim
    FROM bf_refs r JOIN bf_lines l USING (match_group_id)
    WHERE l.status IN ('CONFIRMED', 'PROPOSED');

    INSERT INTO bank_match_groups (match_group_id, tenant_id, legal_entity_id, bank_account_id, status, method,
        book_ref_type, currency, bank_total, book_total, difference, proposed_by_principal_id, proposed_at,
        decided_by_principal_id, decided_at, reversed_by_principal_id, reversed_at, reversal_reason, source,
        legacy_issue, correlation_id)
    SELECT l.match_group_id, l.tenant_id, l.legal_entity_id, l.bank_account_id, l.status, 'LEGACY',
           COALESCE((SELECT MIN(r.ref_type) FROM bf_refs r WHERE r.match_group_id = l.match_group_id), 'NONE'),
           l.currency_code, l.amount,
           COALESCE((SELECT SUM(r.amount) FROM bf_refs r WHERE r.match_group_id = l.match_group_id), 0),
           l.amount - COALESCE((SELECT SUM(r.amount) FROM bf_refs r WHERE r.match_group_id = l.match_group_id), 0),
           l.proposed_by, l.proposed_at, l.decided_by, l.decided_at, l.reversed_by, l.reversed_at, l.reversal_reason,
           'legacy-backfill',
           CASE WHEN NOT EXISTS (SELECT 1 FROM bf_refs r WHERE r.match_group_id = l.match_group_id)
                    THEN 'no_counterpart_recorded'
                WHEN EXISTS (SELECT 1 FROM bf_rank k WHERE k.match_group_id = l.match_group_id AND k.double_claim)
                    THEN 'double_claim' END,
           l.correlation_id
    FROM bf_lines l;

    INSERT INTO bank_match_group_bank_items (match_group_id, tenant_id, statement_line_id, amount, active)
    SELECT match_group_id, tenant_id, statement_line_id, amount, status IN ('CONFIRMED', 'PROPOSED') FROM bf_lines;

    INSERT INTO bank_match_group_book_items (match_group_id, tenant_id, ref_type, ref_id, amount, active, legacy_double_claim)
    SELECT r.match_group_id, r.tenant_id, r.ref_type, r.ref_id, r.amount, l.status IN ('CONFIRMED', 'PROPOSED'),
           COALESCE((SELECT k.double_claim FROM bf_rank k WHERE k.match_group_id = r.match_group_id
                     AND k.ref_type = r.ref_type AND k.ref_id = r.ref_id), false)
    FROM bf_refs r JOIN bf_lines l USING (match_group_id);

    DROP TABLE bf_rank;
    DROP TABLE bf_refs;
    DROP TABLE bf_lines;
END $$;

SELECT backfill_bank_match_groups();

COMMIT;
