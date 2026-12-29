-- Migration: 000021_bank_account_entity_scope.up.sql
--
-- BR-11a (SPEC_DEVIATIONS A12): "the account-to-entity invariant is documented but not constrained in the schema ...
-- the better fix is a fail-closed check plus a data constraint". A bank account belongs to one legal entity (Banking
-- spec: BNK-01 owns "Bank-account identity, ownership evidence"; Data Model §5.3: every material execution object
-- resolves to one legal entity). Until now a line or run for entity B could be put on entity A's account and then
-- frozen and certified under A.
--
-- bank_account_scopes: one row per (tenant, bank account) naming its legal entity, and how that was established:
--   'BNK-01'          verified against treasury-svc before first use (the service does this);
--   'first-use'       bound by the first insert that reached the database without that check (other code paths,
--                     tests); the service verifies it against BNK-01 the next time it uses the account;
--   'legacy-backfill' derived from rows that existed before this migration; verified the same way.
--   conflict = true   existing rows tie the account to more than one entity: legal_entity_id is NULL and every new
--                     line or run on the account is refused until a person resolves it (never guessed).
--
-- A BEFORE INSERT/UPDATE trigger on statement_lines and reconciliation_runs binds an unbound account to the row's
-- entity, then refuses the row if the account is in conflict or belongs to another entity. The refusals are
-- check_violation errors naming constraint bank_account_entity_scope / bank_account_scope_conflict, which the store
-- maps to domain errors. Concurrent first inserts serialise on the primary key.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE bank_account_scopes (
    tenant_id        UUID NOT NULL,
    bank_account_id  UUID NOT NULL,
    legal_entity_id  UUID,
    scope_source     VARCHAR(32) NOT NULL,
    conflict         BOOLEAN NOT NULL DEFAULT false,
    bound_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    verified_at      TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, bank_account_id),
    CONSTRAINT bank_account_scopes_source CHECK (scope_source IN ('BNK-01', 'first-use', 'legacy-backfill')),
    CONSTRAINT bank_account_scopes_entity CHECK ((conflict AND legal_entity_id IS NULL) OR (NOT conflict AND legal_entity_id IS NOT NULL))
);

ALTER TABLE bank_account_scopes ENABLE ROW LEVEL SECURITY;
ALTER TABLE bank_account_scopes FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON bank_account_scopes
    FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

-- Derive scopes from existing rows. Idempotent: accounts already in the registry are left alone.
CREATE OR REPLACE FUNCTION backfill_bank_account_scopes() RETURNS void LANGUAGE sql AS $$
    INSERT INTO bank_account_scopes (tenant_id, bank_account_id, legal_entity_id, scope_source, conflict)
    SELECT tenant_id, bank_account_id,
           CASE WHEN COUNT(DISTINCT legal_entity_id) = 1 THEN MIN(legal_entity_id::text)::uuid END,
           'legacy-backfill',
           COUNT(DISTINCT legal_entity_id) > 1
    FROM (
        SELECT tenant_id, bank_account_id, legal_entity_id FROM statement_lines
        UNION ALL
        SELECT tenant_id, bank_account_id, legal_entity_id FROM reconciliation_runs
    ) existing
    GROUP BY tenant_id, bank_account_id
    ON CONFLICT (tenant_id, bank_account_id) DO NOTHING
$$;

SELECT backfill_bank_account_scopes();

CREATE OR REPLACE FUNCTION enforce_bank_account_entity_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    scope bank_account_scopes%ROWTYPE;
BEGIN
    INSERT INTO bank_account_scopes (tenant_id, bank_account_id, legal_entity_id, scope_source)
    VALUES (NEW.tenant_id, NEW.bank_account_id, NEW.legal_entity_id, 'first-use')
    ON CONFLICT (tenant_id, bank_account_id) DO NOTHING;

    SELECT * INTO scope FROM bank_account_scopes
    WHERE tenant_id = NEW.tenant_id AND bank_account_id = NEW.bank_account_id;

    IF scope.conflict THEN
        RAISE EXCEPTION 'bank account % is tied to more than one legal entity', NEW.bank_account_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'bank_account_scope_conflict';
    END IF;
    IF scope.legal_entity_id <> NEW.legal_entity_id THEN
        RAISE EXCEPTION 'bank account % belongs to legal entity %, not %', NEW.bank_account_id, scope.legal_entity_id, NEW.legal_entity_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'bank_account_entity_scope';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER trg_statement_lines_entity_scope
    BEFORE INSERT OR UPDATE OF bank_account_id, legal_entity_id ON statement_lines
    FOR EACH ROW EXECUTE FUNCTION enforce_bank_account_entity_scope();
CREATE TRIGGER trg_reconciliation_runs_entity_scope
    BEFORE INSERT OR UPDATE OF bank_account_id, legal_entity_id ON reconciliation_runs
    FOR EACH ROW EXECUTE FUNCTION enforce_bank_account_entity_scope();

COMMIT;
