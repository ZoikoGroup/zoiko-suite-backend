-- Migration: 000020_reconciling_items.up.sql
--
-- BR-02c. ZS-CONTROL-001 §10: "Timing differences: identify as reconciling item with expected clearing date; do not
-- treat as permanent mismatch." §14: "Outstanding items carry expected clearing date and age until cleared." §20:
-- "Clearance requires authoritative correction ... not manual status-only closure." §22: cash close gate needs
-- "reconciling items classified and aged".
--
-- reconciling_items: one declared timing difference on a frozen, unmatched BOOK item (a deposit in transit or an
-- outstanding payment). The declared facts (item, amount, currency, journal, dates, category, reason, evidence,
-- declarer) are copied from the frozen book population and are immutable; only the lifecycle moves, and only
-- PENDING_APPROVAL -> APPROVED | REJECTED, APPROVED -> CLEARED (set by a later run's certification). Never deleted.
-- reconciling_item_transitions: append-only history of every transition.
-- reconciliation_certificates: how many approved reconciling items a certificate relied on, and their total.
--
-- New tables and nullable/defaulted columns: catalog-only on existing data.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE reconciling_items (
    reconciling_item_id      UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id                UUID NOT NULL,
    legal_entity_id          UUID NOT NULL,
    bank_account_id          UUID NOT NULL,
    run_id                   UUID NOT NULL REFERENCES reconciliation_runs(run_id),
    population_id            UUID NOT NULL REFERENCES reconciliation_populations(population_id),
    book_record_id           VARCHAR(255) NOT NULL,
    journal_id               VARCHAR(255) NOT NULL,
    amount                   NUMERIC NOT NULL,
    currency                 VARCHAR(16) NOT NULL,
    transaction_date         DATE NOT NULL,
    category                 VARCHAR(32) NOT NULL,
    expected_clearing_date   DATE NOT NULL,
    reason                   TEXT NOT NULL,
    evidence_refs            TEXT[] NOT NULL DEFAULT '{}',
    status                   VARCHAR(32) NOT NULL DEFAULT 'PENDING_APPROVAL',
    declared_by_principal_id VARCHAR(255) NOT NULL,
    declared_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by_principal_id  VARCHAR(255),
    decided_at               TIMESTAMPTZ,
    decision_reason          TEXT,
    cleared_by_run_id        UUID REFERENCES reconciliation_runs(run_id),
    cleared_at               TIMESTAMPTZ,
    correlation_id           VARCHAR(255) NOT NULL,
    version                  INTEGER NOT NULL DEFAULT 1,

    CONSTRAINT reconciling_items_money_precision CHECK (scale(amount) <= 12 AND abs(amount) < 1e26),
    CONSTRAINT reconciling_items_category CHECK (
        (category = 'DEPOSIT_IN_TRANSIT' AND amount > 0) OR (category = 'OUTSTANDING_PAYMENT' AND amount < 0)),
    CONSTRAINT reconciling_items_status CHECK (status IN ('PENDING_APPROVAL', 'APPROVED', 'REJECTED', 'CLEARED')),
    CONSTRAINT reconciling_items_clearing_date CHECK (expected_clearing_date >= transaction_date),
    CONSTRAINT reconciling_items_reason CHECK (btrim(reason) <> '' AND length(reason) <= 2000),
    CONSTRAINT reconciling_items_maker_checker CHECK (
        decided_by_principal_id IS NULL OR decided_by_principal_id <> declared_by_principal_id),
    CONSTRAINT reconciling_items_decided CHECK (
        (status = 'PENDING_APPROVAL' AND decided_by_principal_id IS NULL AND decided_at IS NULL)
        OR (status <> 'PENDING_APPROVAL' AND decided_by_principal_id IS NOT NULL AND decided_at IS NOT NULL)),
    CONSTRAINT reconciling_items_rejection_reason CHECK (
        status <> 'REJECTED' OR (decision_reason IS NOT NULL AND btrim(decision_reason) <> '')),
    CONSTRAINT reconciling_items_cleared CHECK (
        (status = 'CLEARED') = (cleared_by_run_id IS NOT NULL AND cleared_at IS NOT NULL))
);

-- One live declaration per frozen book item: a rejected one may be followed by a new declaration.
CREATE UNIQUE INDEX uq_reconciling_items_live_book_record
    ON reconciling_items (population_id, book_record_id) WHERE status <> 'REJECTED';
CREATE INDEX idx_reconciling_items_run ON reconciling_items (tenant_id, run_id);
CREATE INDEX idx_reconciling_items_account_status ON reconciling_items (tenant_id, bank_account_id, status, declared_at);
CREATE INDEX idx_reconciling_items_open_journal ON reconciling_items (tenant_id, bank_account_id, journal_id)
    WHERE status = 'APPROVED';

ALTER TABLE reconciling_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE reconciling_items FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON reconciling_items
    FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

-- The declared facts are immutable and the lifecycle only moves forward; rows are never deleted.
CREATE OR REPLACE FUNCTION guard_reconciling_item_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'reconciling_items are never deleted; reject or clear them';
    END IF;
    IF (NEW.reconciling_item_id, NEW.tenant_id, NEW.legal_entity_id, NEW.bank_account_id, NEW.run_id,
        NEW.population_id, NEW.book_record_id, NEW.journal_id, NEW.amount, NEW.currency, NEW.transaction_date,
        NEW.category, NEW.expected_clearing_date, NEW.reason, NEW.evidence_refs, NEW.declared_by_principal_id,
        NEW.declared_at, NEW.correlation_id)
       IS DISTINCT FROM
       (OLD.reconciling_item_id, OLD.tenant_id, OLD.legal_entity_id, OLD.bank_account_id, OLD.run_id,
        OLD.population_id, OLD.book_record_id, OLD.journal_id, OLD.amount, OLD.currency, OLD.transaction_date,
        OLD.category, OLD.expected_clearing_date, OLD.reason, OLD.evidence_refs, OLD.declared_by_principal_id,
        OLD.declared_at, OLD.correlation_id) THEN
        RAISE EXCEPTION 'reconciling_items declared facts are immutable';
    END IF;
    IF NOT ((OLD.status = 'PENDING_APPROVAL' AND NEW.status IN ('APPROVED', 'REJECTED'))
            OR (OLD.status = 'APPROVED' AND NEW.status = 'CLEARED')) THEN
        RAISE EXCEPTION 'reconciling_items status % -> % is not allowed', OLD.status, NEW.status;
    END IF;
    IF NEW.version <> OLD.version + 1 THEN
        RAISE EXCEPTION 'reconciling_items version must advance by one';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_guard_reconciling_item_mutation
    BEFORE UPDATE OR DELETE ON reconciling_items
    FOR EACH ROW EXECUTE FUNCTION guard_reconciling_item_mutation();

CREATE TABLE reconciling_item_transitions (
    transition_id         BIGSERIAL PRIMARY KEY,
    reconciling_item_id   UUID NOT NULL REFERENCES reconciling_items(reconciling_item_id),
    tenant_id             UUID NOT NULL,
    from_status           VARCHAR(32),
    to_status             VARCHAR(32) NOT NULL,
    acted_by_principal_id VARCHAR(255) NOT NULL,
    acted_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    reason                TEXT,
    run_id                UUID,
    correlation_id        VARCHAR(255) NOT NULL DEFAULT ''
);

CREATE INDEX idx_reconciling_item_transitions_item ON reconciling_item_transitions (reconciling_item_id, transition_id);

ALTER TABLE reconciling_item_transitions ENABLE ROW LEVEL SECURITY;
ALTER TABLE reconciling_item_transitions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON reconciling_item_transitions
    FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

CREATE OR REPLACE FUNCTION reject_reconciling_item_transition_mutation() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'reconciling_item_transitions rows are append-only evidence';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_reject_reconciling_item_transition_mutation
    BEFORE UPDATE OR DELETE ON reconciling_item_transitions
    FOR EACH ROW EXECUTE FUNCTION reject_reconciling_item_transition_mutation();

ALTER TABLE reconciliation_certificates
    ADD COLUMN approved_reconciling_item_count  INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN approved_reconciling_item_amount NUMERIC NOT NULL DEFAULT 0;

COMMIT;
