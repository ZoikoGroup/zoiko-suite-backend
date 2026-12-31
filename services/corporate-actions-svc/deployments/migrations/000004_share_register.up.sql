-- LEG-03 Shareholder / Ownership Register (ZoikoSuite Legal, Corporate Governance & Contract Lifecycle spec, s5).
--
-- Share classes, an append-only share-transaction ledger and certified ownership snapshots. Holder positions and
-- the cap table are DERIVED from the ledger and never stored. A correction is a reversal transaction that
-- supersedes the original; no row is edited to change quantities, holders or dates.

CREATE TABLE IF NOT EXISTS share_classes (
    share_class_id      TEXT          NOT NULL,
    tenant_id           TEXT          NOT NULL,
    legal_entity_id     TEXT          NOT NULL,
    class_code          TEXT          NOT NULL,
    name                TEXT          NOT NULL,
    nominal_value       NUMERIC(20,6) NOT NULL DEFAULT 0,
    currency            TEXT          NOT NULL DEFAULT '',
    -- The constitutional authority to issue. Issuance is refused past it.
    authorized_quantity BIGINT        NOT NULL,
    voting_rights       BOOLEAN       NOT NULL DEFAULT TRUE,
    status              TEXT          NOT NULL DEFAULT 'ACTIVE',
    created_by          TEXT          NOT NULL,
    created_at          TIMESTAMPTZ   NOT NULL DEFAULT now(),
    PRIMARY KEY (share_class_id, tenant_id),
    CONSTRAINT uq_share_class_code UNIQUE (tenant_id, legal_entity_id, class_code),
    CONSTRAINT ck_share_class_authorized CHECK (authorized_quantity > 0),
    CONSTRAINT ck_share_class_status CHECK (status IN ('ACTIVE', 'CLOSED'))
);

CREATE TABLE IF NOT EXISTS share_transactions (
    txn_id           TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    legal_entity_id  TEXT        NOT NULL,
    share_class_id   TEXT        NOT NULL,
    txn_type         TEXT        NOT NULL,
    quantity         BIGINT      NOT NULL,
    from_holder_id   TEXT,
    to_holder_id     TEXT,
    effective_date   DATE        NOT NULL,
    status           TEXT        NOT NULL DEFAULT 'PROPOSED',
    resolution_id    TEXT,
    consideration_ref TEXT,
    instrument_ref   TEXT,
    -- A correction: this row reverses the named transaction once it takes effect.
    reverses_txn_id  TEXT,
    reversal_reason  TEXT,
    register_ref     TEXT,
    created_by       TEXT        NOT NULL,
    approved_by      TEXT,
    approved_at      TIMESTAMPTZ,
    effected_by      TEXT,
    effected_at      TIMESTAMPTZ,
    registered_by    TEXT,
    registered_at    TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (txn_id, tenant_id),
    CONSTRAINT fk_share_txn_class FOREIGN KEY (share_class_id, tenant_id) REFERENCES share_classes (share_class_id, tenant_id),
    CONSTRAINT ck_share_txn_type CHECK (txn_type IN ('ISSUE', 'TRANSFER', 'CANCEL')),
    CONSTRAINT ck_share_txn_status CHECK (status IN ('PROPOSED', 'APPROVED', 'EFFECTIVE', 'REGISTERED', 'SUPERSEDED')),
    CONSTRAINT ck_share_txn_quantity CHECK (quantity > 0),
    CONSTRAINT ck_share_txn_holders CHECK (
        (txn_type = 'ISSUE'    AND from_holder_id IS NULL     AND to_holder_id IS NOT NULL) OR
        (txn_type = 'TRANSFER' AND from_holder_id IS NOT NULL AND to_holder_id IS NOT NULL AND from_holder_id <> to_holder_id) OR
        (txn_type = 'CANCEL'   AND from_holder_id IS NOT NULL AND to_holder_id IS NULL)
    ),
    CONSTRAINT ck_share_txn_reversal_reason CHECK (reverses_txn_id IS NULL OR COALESCE(reversal_reason, '') <> '')
);

-- A transaction can be reversed once.
CREATE UNIQUE INDEX IF NOT EXISTS uq_share_txn_reverses
    ON share_transactions (tenant_id, reverses_txn_id) WHERE reverses_txn_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_share_txn_entity_class ON share_transactions (tenant_id, legal_entity_id, share_class_id, effective_date);
CREATE INDEX IF NOT EXISTS idx_share_txn_status ON share_transactions (tenant_id, status);

CREATE TABLE IF NOT EXISTS ownership_snapshots (
    snapshot_id     TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    legal_entity_id TEXT        NOT NULL,
    as_of           DATE        NOT NULL,
    cap_table       JSONB       NOT NULL,
    content_hash    TEXT        NOT NULL,
    certified_by    TEXT        NOT NULL,
    certified_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (snapshot_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_ownership_snapshots_entity ON ownership_snapshots (tenant_id, legal_entity_id, as_of DESC);

-- Append-only: ledger rows are never deleted, and the facts of a transaction never change. Only its lifecycle
-- columns (status and the approval / effect / registration stamps) move. A certified snapshot never changes.
CREATE OR REPLACE FUNCTION share_register_append_only() RETURNS trigger AS $$
BEGIN
    IF TG_TABLE_NAME = 'share_transactions' THEN
        IF TG_OP = 'DELETE' THEN
            RAISE EXCEPTION 'share_transactions is append-only: rows cannot be deleted';
        END IF;
        IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
           OR NEW.share_class_id IS DISTINCT FROM OLD.share_class_id
           OR NEW.txn_type IS DISTINCT FROM OLD.txn_type
           OR NEW.quantity IS DISTINCT FROM OLD.quantity
           OR NEW.from_holder_id IS DISTINCT FROM OLD.from_holder_id
           OR NEW.to_holder_id IS DISTINCT FROM OLD.to_holder_id
           OR NEW.effective_date IS DISTINCT FROM OLD.effective_date
           OR NEW.reverses_txn_id IS DISTINCT FROM OLD.reverses_txn_id
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'share_transactions: the facts of a transaction cannot be edited; reverse it instead';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_share_transactions_append_only ON share_transactions;
CREATE TRIGGER trg_share_transactions_append_only BEFORE UPDATE OR DELETE ON share_transactions
    FOR EACH ROW EXECUTE FUNCTION share_register_append_only();
DROP TRIGGER IF EXISTS trg_ownership_snapshots_append_only ON ownership_snapshots;
CREATE TRIGGER trg_ownership_snapshots_append_only BEFORE UPDATE OR DELETE ON ownership_snapshots
    FOR EACH ROW EXECUTE FUNCTION share_register_append_only();

ALTER TABLE share_classes ENABLE ROW LEVEL SECURITY;
ALTER TABLE share_classes FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS share_classes_tenant_isolation ON share_classes;
CREATE POLICY share_classes_tenant_isolation ON share_classes FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE share_transactions ENABLE ROW LEVEL SECURITY;
ALTER TABLE share_transactions FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS share_transactions_tenant_isolation ON share_transactions;
CREATE POLICY share_transactions_tenant_isolation ON share_transactions FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE ownership_snapshots ENABLE ROW LEVEL SECURITY;
ALTER TABLE ownership_snapshots FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ownership_snapshots_tenant_isolation ON ownership_snapshots;
CREATE POLICY ownership_snapshots_tenant_isolation ON ownership_snapshots FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
