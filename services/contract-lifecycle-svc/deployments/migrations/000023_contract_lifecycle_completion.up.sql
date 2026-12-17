-- LEG-05 completion: what the audit of the spec (§7) found missing.
--
--   contract_versions        now carry the commercial terms, so two versions can be compared. Versions written before
--                            this migration did not capture them; content_captured says which is which, and a
--                            comparison reports NOT_CAPTURED for those instead of guessing.
--   contract_approval_trail  append-only trail of submit, approve, invalidate, send-for-signature, execute, archive.
--   contract_parties         parties and roles beyond the contract's own entity and its primary counterparty.
--   contract_novations       assignment or novation of an effective contract to a new counterparty.
--   contract_review_policies tenant-set rules for which reviews (finance, tax, security, privacy, procurement,
--                            commercial) a contract needs before approval, by contract type and value. No rows
--                            means no review is required: nothing is assumed on the tenant's behalf.
--   contract_reviews         the reviews themselves, each bound to the contract version it was requested at.
--   contract_clauses         the clauses a contract is built from, with the version and text hash seen when linked.
--
-- approved_document_* hold the digest sealed at approval. If the document presented at execution differs, the
-- approval is invalidated (LEG-05 "final document digest changed after approval invalidates approval").
BEGIN;

ALTER TABLE contract_versions ADD COLUMN IF NOT EXISTS counterparty_name TEXT;
ALTER TABLE contract_versions ADD COLUMN IF NOT EXISTS currency          TEXT;
ALTER TABLE contract_versions ADD COLUMN IF NOT EXISTS total_value       NUMERIC(20,4);
ALTER TABLE contract_versions ADD COLUMN IF NOT EXISTS jurisdiction      TEXT;
ALTER TABLE contract_versions ADD COLUMN IF NOT EXISTS template_id       TEXT;
ALTER TABLE contract_versions ADD COLUMN IF NOT EXISTS document_hash     TEXT;
ALTER TABLE contract_versions ADD COLUMN IF NOT EXISTS content_captured  BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE contracts ADD COLUMN IF NOT EXISTS approved_document_hash     TEXT;
ALTER TABLE contracts ADD COLUMN IF NOT EXISTS approved_document_vault_id TEXT;
ALTER TABLE contracts DROP CONSTRAINT IF EXISTS ck_contract_approved_hash;
ALTER TABLE contracts ADD CONSTRAINT ck_contract_approved_hash
    CHECK (approved_document_hash IS NULL OR approved_document_hash ~ '^[0-9a-f]{64}$');

-- ---- approval trail ----
CREATE TABLE IF NOT EXISTS contract_approval_trail (
    trail_id               TEXT        NOT NULL,
    tenant_id              TEXT        NOT NULL,
    contract_id            TEXT        NOT NULL,
    legal_entity_id        TEXT        NOT NULL,
    event                  TEXT        NOT NULL,
    actor_id               TEXT        NOT NULL,
    contract_version       INTEGER,
    governance_decision_id TEXT,
    document_hash          TEXT,
    reason                 TEXT        NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (trail_id, tenant_id),
    CONSTRAINT ck_trail_event CHECK (event IN
        ('SUBMITTED','APPROVED','APPROVAL_INVALIDATED','SENT_FOR_SIGNATURE','EXECUTED','ARCHIVED'))
);
CREATE INDEX IF NOT EXISTS idx_contract_trail ON contract_approval_trail (tenant_id, contract_id, created_at);

-- Contracts that already moved before this migration: rebuild what the contract row itself recorded.
INSERT INTO contract_approval_trail (trail_id, tenant_id, contract_id, legal_entity_id, event, actor_id, created_at, reason)
SELECT 'cat-bf-s-' || contract_id, tenant_id, contract_id, legal_entity_id, 'SUBMITTED', submitted_by, submitted_at,
       'backfilled from the contract record'
  FROM contracts WHERE submitted_at IS NOT NULL AND submitted_by IS NOT NULL
ON CONFLICT DO NOTHING;
INSERT INTO contract_approval_trail (trail_id, tenant_id, contract_id, legal_entity_id, event, actor_id, created_at,
                                     governance_decision_id, reason)
SELECT 'cat-bf-a-' || contract_id, tenant_id, contract_id, legal_entity_id, 'APPROVED', approved_by, approved_at,
       governance_decision_id, 'backfilled from the contract record'
  FROM contracts WHERE approved_at IS NOT NULL AND approved_by IS NOT NULL
ON CONFLICT DO NOTHING;
INSERT INTO contract_approval_trail (trail_id, tenant_id, contract_id, legal_entity_id, event, actor_id, created_at, reason)
SELECT 'cat-bf-g-' || contract_id, tenant_id, contract_id, legal_entity_id, 'SENT_FOR_SIGNATURE', created_by, signature_sent_at,
       'backfilled from the contract record; the sender was not recorded, the creator is shown'
  FROM contracts WHERE signature_sent_at IS NOT NULL
ON CONFLICT DO NOTHING;
INSERT INTO contract_approval_trail (trail_id, tenant_id, contract_id, legal_entity_id, event, actor_id, created_at,
                                     document_hash, reason)
SELECT 'cat-bf-x-' || contract_id, tenant_id, contract_id, legal_entity_id, 'EXECUTED',
       COALESCE(execution_recorded_by, signed_by, created_by), executed_at, document_hash,
       'backfilled from the contract record'
  FROM contracts WHERE executed_at IS NOT NULL
ON CONFLICT DO NOTHING;

-- ---- parties ----
CREATE TABLE IF NOT EXISTS contract_parties (
    party_id        TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    contract_id     TEXT        NOT NULL,
    legal_entity_id TEXT        NOT NULL,
    role            TEXT        NOT NULL,
    name            TEXT        NOT NULL,
    party_ref       TEXT,
    -- Whether the party exists, and is who it says it is, is not checked: there is no identity source wired here.
    identity_check  TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    notes           TEXT        NOT NULL DEFAULT '',
    created_by      TEXT        NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_on        DATE,
    ended_by        TEXT,
    ended_reason    TEXT,
    PRIMARY KEY (party_id, tenant_id),
    CONSTRAINT ck_party_role CHECK (role IN ('COUNTERPARTY','GUARANTOR','ASSIGNEE','SUBCONTRACTOR','AFFILIATE','AGENT','OTHER')),
    CONSTRAINT ck_party_name CHECK (btrim(name) <> ''),
    CONSTRAINT ck_party_check CHECK (identity_check IN ('NOT_CHECKED')),
    CONSTRAINT ck_party_end CHECK (ended_on IS NULL OR (COALESCE(ended_by,'') <> '' AND COALESCE(ended_reason,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_contract_parties ON contract_parties (tenant_id, contract_id);

-- ---- novations ----
CREATE TABLE IF NOT EXISTS contract_novations (
    novation_id            TEXT        NOT NULL,
    tenant_id              TEXT        NOT NULL,
    contract_id            TEXT        NOT NULL,
    legal_entity_id        TEXT        NOT NULL,
    kind                   TEXT        NOT NULL,
    from_counterparty_id   TEXT        NOT NULL,
    from_counterparty_name TEXT        NOT NULL,
    to_counterparty_id     TEXT        NOT NULL,
    to_counterparty_name   TEXT        NOT NULL,
    effective_on           DATE        NOT NULL,
    reason                 TEXT        NOT NULL,
    -- The signed assignment or novation agreement, or the counterparty's consent. Never taken on trust: it is cited.
    consent_evidence_ref   TEXT        NOT NULL,
    document_vault_id      TEXT,
    contract_version       INTEGER     NOT NULL,
    recorded_by            TEXT        NOT NULL,
    recorded_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (novation_id, tenant_id),
    CONSTRAINT ck_novation_kind CHECK (kind IN ('ASSIGNMENT','NOVATION')),
    CONSTRAINT ck_novation_diff CHECK (from_counterparty_id <> to_counterparty_id),
    CONSTRAINT ck_novation_evidence CHECK (btrim(consent_evidence_ref) <> '' AND btrim(reason) <> '')
);
CREATE INDEX IF NOT EXISTS idx_contract_novations ON contract_novations (tenant_id, contract_id, recorded_at);

-- ---- review policies and reviews ----
CREATE TABLE IF NOT EXISTS contract_review_policies (
    policy_id     TEXT          NOT NULL,
    tenant_id     TEXT          NOT NULL,
    contract_type TEXT,
    min_value     NUMERIC(20,4),
    review_kind   TEXT          NOT NULL,
    created_by    TEXT          NOT NULL,
    created_at    TIMESTAMPTZ   NOT NULL DEFAULT now(),
    retired_at    TIMESTAMPTZ,
    retired_by    TEXT,
    PRIMARY KEY (policy_id, tenant_id),
    CONSTRAINT ck_policy_kind CHECK (review_kind IN ('COMMERCIAL','FINANCE','TAX','SECURITY','PRIVACY','PROCUREMENT')),
    CONSTRAINT ck_policy_value CHECK (min_value IS NULL OR min_value >= 0)
);

CREATE TABLE IF NOT EXISTS contract_reviews (
    review_id        TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    contract_id      TEXT        NOT NULL,
    legal_entity_id  TEXT        NOT NULL,
    review_kind      TEXT        NOT NULL,
    contract_version INTEGER     NOT NULL,
    status           TEXT        NOT NULL DEFAULT 'REQUESTED',
    requested_by     TEXT        NOT NULL,
    requested_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_by       TEXT,
    decided_at       TIMESTAMPTZ,
    decision_note    TEXT,
    PRIMARY KEY (review_id, tenant_id),
    CONSTRAINT ck_review_kind CHECK (review_kind IN ('COMMERCIAL','FINANCE','TAX','SECURITY','PRIVACY','PROCUREMENT')),
    CONSTRAINT ck_review_status CHECK (status IN ('REQUESTED','APPROVED','CHANGES_REQUIRED')),
    CONSTRAINT ck_review_decision CHECK (status = 'REQUESTED' OR (decided_by IS NOT NULL AND decided_at IS NOT NULL
        AND decided_by <> requested_by AND COALESCE(decision_note,'') <> ''))
);
CREATE INDEX IF NOT EXISTS idx_contract_reviews ON contract_reviews (tenant_id, contract_id, review_kind);

-- ---- clause links ----
CREATE TABLE IF NOT EXISTS contract_clauses (
    link_id         TEXT        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    contract_id     TEXT        NOT NULL,
    legal_entity_id TEXT        NOT NULL,
    clause_id       TEXT        NOT NULL,
    -- What clause-template-svc said at link time. NOT_CHECKED when it was not asked or did not answer.
    clause_check    TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    clause_version  INTEGER,
    clause_status   TEXT,
    clause_text_hash TEXT,
    position        INTEGER     NOT NULL DEFAULT 0,
    linked_by       TEXT        NOT NULL,
    linked_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    removed_at      TIMESTAMPTZ,
    removed_by      TEXT,
    removal_reason  TEXT,
    PRIMARY KEY (link_id, tenant_id),
    CONSTRAINT ck_clause_check CHECK (clause_check IN ('NOT_CHECKED','ACTIVE','NOT_ACTIVE','NOT_FOUND')),
    CONSTRAINT ck_clause_hash CHECK (clause_text_hash IS NULL OR clause_text_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT ck_clause_removed CHECK (removed_at IS NULL OR (COALESCE(removed_by,'') <> '' AND COALESCE(removal_reason,'') <> ''))
);
CREATE UNIQUE INDEX IF NOT EXISTS uk_contract_clause_live ON contract_clauses (tenant_id, contract_id, clause_id) WHERE removed_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_contract_clauses_clause ON contract_clauses (tenant_id, clause_id);

-- ---- guards: the history tables are append-only, the others only move one way ----
CREATE OR REPLACE FUNCTION contract_ext_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is append-only: rows are never deleted', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME IN ('contract_approval_trail','contract_novations') THEN
        RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
    END IF;
    IF TG_TABLE_NAME = 'contract_parties' THEN
        IF OLD.ended_on IS NOT NULL THEN RAISE EXCEPTION 'contract_parties: an ended party is final'; END IF;
        IF NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.role IS DISTINCT FROM OLD.role
           OR NEW.name IS DISTINCT FROM OLD.name OR NEW.party_ref IS DISTINCT FROM OLD.party_ref
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'contract_parties: a party cannot be edited, only ended';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'contract_review_policies' THEN
        IF OLD.retired_at IS NOT NULL THEN RAISE EXCEPTION 'contract_review_policies: a retired policy is final'; END IF;
        IF NEW.contract_type IS DISTINCT FROM OLD.contract_type OR NEW.min_value IS DISTINCT FROM OLD.min_value
           OR NEW.review_kind IS DISTINCT FROM OLD.review_kind OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'contract_review_policies: a policy cannot be edited, only retired';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'contract_reviews' THEN
        IF OLD.status <> 'REQUESTED' THEN RAISE EXCEPTION 'contract_reviews: a decided review is final'; END IF;
        IF NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.review_kind IS DISTINCT FROM OLD.review_kind
           OR NEW.contract_version IS DISTINCT FROM OLD.contract_version OR NEW.requested_by IS DISTINCT FROM OLD.requested_by THEN
            RAISE EXCEPTION 'contract_reviews: only the decision can be written';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'contract_clauses' THEN
        IF OLD.removed_at IS NOT NULL THEN RAISE EXCEPTION 'contract_clauses: a removed link is final'; END IF;
        IF NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.clause_id IS DISTINCT FROM OLD.clause_id
           OR NEW.clause_version IS DISTINCT FROM OLD.clause_version OR NEW.clause_text_hash IS DISTINCT FROM OLD.clause_text_hash
           OR NEW.clause_check IS DISTINCT FROM OLD.clause_check OR NEW.linked_by IS DISTINCT FROM OLD.linked_by THEN
            RAISE EXCEPTION 'contract_clauses: a link cannot be edited, only removed';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['contract_approval_trail','contract_parties','contract_novations',
                             'contract_review_policies','contract_reviews','contract_clauses'] LOOP
        EXECUTE format('DROP TRIGGER IF EXISTS trg_%s_guard ON %I', t, t);
        EXECUTE format('CREATE TRIGGER trg_%s_guard BEFORE UPDATE OR DELETE ON %I FOR EACH ROW EXECUTE FUNCTION contract_ext_guard()', t, t);
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS %I ON %I', t || '_tenant_isolation', t);
        EXECUTE format('CREATE POLICY %I ON %I FOR ALL USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))',
            t || '_tenant_isolation', t);
    END LOOP;
END $$;

COMMIT;
