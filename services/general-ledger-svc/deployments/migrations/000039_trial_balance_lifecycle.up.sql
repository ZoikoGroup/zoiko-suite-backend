-- Migration: 000039_trial_balance_lifecycle.up.sql
--
-- ACC-15 Trial Balance: "Generated → Validated → Superseded/Expired when newer watermark selected; immutable generation
-- metadata." "Dataset must reconcile to ledger watermark; projection mismatch blocks snapshot certification." "Persist
-- query scope, watermark, totals, validation result and creator." Events: TrialBalanceGenerated / Validated /
-- MismatchDetected.
--
-- trial_balance_snapshots is append-only (000006), and stays so: the generation metadata is immutable. The lifecycle
-- is a second append-only table of what happened to a dataset afterwards; its current state is derived (SUPERSEDED if
-- superseded, else VALIDATED if validated, else GENERATED). A failed validation is recorded too, as evidence.
--
-- New generation metadata (nullable: datasets compiled before this migration have none and read back as such):
--   book_id       the book scope; NULL is every book of the entity (what compile always did)
--   ledger_entry_watermark   MAX(ledger_entries.entry_seq) of the scope, read in the same snapshot as the lines: the
--                 ledger point validation reconciles to (ledger_watermark stays MAX(journal_seq) of the journals)
--   total_debit / total_credit / line_count   the dataset's totals
-- and per line the debit and credit totals behind the net balance ("debit, credit and balance datasets").

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE trial_balance_snapshots
    ADD COLUMN book_id      VARCHAR(255),
    ADD COLUMN ledger_entry_watermark BIGINT,
    ADD COLUMN total_debit  NUMERIC,
    ADD COLUMN total_credit NUMERIC,
    ADD COLUMN line_count   INTEGER;

ALTER TABLE trial_balance_lines
    ADD COLUMN debit_total  NUMERIC,
    ADD COLUMN credit_total NUMERIC;

CREATE INDEX IF NOT EXISTS idx_tb_snapshots_scope
    ON trial_balance_snapshots (tenant_id, legal_entity_id, fiscal_period, COALESCE(book_id, ''), ledger_watermark);

CREATE TABLE trial_balance_events (
    trial_balance_event_id    UUID PRIMARY KEY,
    tenant_id                 UUID NOT NULL,
    trial_balance_snapshot_id UUID NOT NULL REFERENCES trial_balance_snapshots (trial_balance_snapshot_id),
    event_type                VARCHAR(30) NOT NULL,
    -- VALIDATED / MISMATCH_DETECTED: the reconciliation to the ledger (ledger totals, differences).
    result                    JSONB NOT NULL DEFAULT '{}'::jsonb,
    -- SUPERSEDED: the validated dataset at a newer watermark that replaced this one.
    superseded_by             UUID REFERENCES trial_balance_snapshots (trial_balance_snapshot_id),
    actor_id                  VARCHAR(255) NOT NULL,
    occurred_at               TIMESTAMPTZ NOT NULL,
    CONSTRAINT trial_balance_events_type CHECK (event_type IN ('VALIDATED', 'MISMATCH_DETECTED', 'SUPERSEDED')),
    CONSTRAINT trial_balance_events_superseded_by CHECK ((event_type = 'SUPERSEDED') = (superseded_by IS NOT NULL))
);

-- A dataset is validated at most once and superseded at most once.
CREATE UNIQUE INDEX uq_tb_events_validated ON trial_balance_events (trial_balance_snapshot_id) WHERE event_type = 'VALIDATED';
CREATE UNIQUE INDEX uq_tb_events_superseded ON trial_balance_events (trial_balance_snapshot_id) WHERE event_type = 'SUPERSEDED';
CREATE INDEX idx_tb_events_snapshot ON trial_balance_events (tenant_id, trial_balance_snapshot_id);

ALTER TABLE trial_balance_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE trial_balance_events FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON trial_balance_events
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::UUID);

CREATE TRIGGER trg_reject_tb_event_update
    BEFORE UPDATE ON trial_balance_events
    FOR EACH ROW EXECUTE FUNCTION reject_trial_balance_mutation();
CREATE TRIGGER trg_reject_tb_event_delete
    BEFORE DELETE ON trial_balance_events
    FOR EACH ROW EXECUTE FUNCTION reject_trial_balance_mutation();

COMMIT;
