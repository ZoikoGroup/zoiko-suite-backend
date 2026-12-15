-- Migration: 000043_effective_run_certificates.up.sql
-- BR-17h, CTO directive D3.3: "keep prior certificate as issued and flag amendment pending ... atomically promote certified
-- successor and change the effective pointer; preserve at most one effective certificate per scope."
--
-- effective_run_certificates is that pointer, one row per (tenant, bank account, statement date):
--   EFFECTIVE          the certificate that currently proves the account-day.
--   AMENDMENT_PENDING  a certified run is being amended: the pointer keeps naming the prior certificate (as issued, never
--                      altered) and the successor run; the account-day is NOT proven until the successor certifies.
-- The primary key is the "at most one effective certificate per scope" rule. A successor's certification flips the pointer in
-- the same transaction as the certificate; the facts are also appended to effective_run_certificate_history. The guard
-- trigger makes the lifecycle and the immutability of the scope hold against any writer.
--
-- Deviation from the directive's letter (SPEC_DEVIATIONS B59): the prior RUN is still marked SUPERSEDED when the amendment is
-- executed, because statement-line state and the BR-03a/BR-17b exclusivity guards belong to one run at a time; the pointer carries
-- the "kept as issued, amendment pending" semantics instead. Existing CERTIFIED, non-superseded runs are given an EFFECTIVE pointer;
-- amendments already in flight before this migration get theirs at their next event. Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS effective_run_certificates (
    tenant_id            UUID NOT NULL,
    legal_entity_id      UUID NOT NULL,
    bank_account_id      UUID NOT NULL,
    statement_date       DATE NOT NULL,
    run_id               UUID NOT NULL REFERENCES reconciliation_runs (run_id),
    certificate_id       UUID NOT NULL REFERENCES reconciliation_certificates (certificate_id),
    state                VARCHAR(20) NOT NULL,
    amendment_request_id UUID REFERENCES run_supersession_requests (request_id),
    successor_run_id     UUID REFERENCES reconciliation_runs (run_id),
    version              BIGINT NOT NULL DEFAULT 1,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, bank_account_id, statement_date),
    CONSTRAINT effective_run_certificates_state CHECK (state IN ('EFFECTIVE', 'AMENDMENT_PENDING')),
    CONSTRAINT effective_run_certificates_pending CHECK (
        (state = 'AMENDMENT_PENDING') = (successor_run_id IS NOT NULL)),
    CONSTRAINT effective_run_certificates_request CHECK (state = 'AMENDMENT_PENDING' OR amendment_request_id IS NULL)
);

CREATE INDEX IF NOT EXISTS idx_effective_run_certificates_pending
    ON effective_run_certificates (tenant_id, legal_entity_id, statement_date) WHERE state = 'AMENDMENT_PENDING';

CREATE TABLE IF NOT EXISTS effective_run_certificate_history (
    event_id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id           UUID NOT NULL,
    bank_account_id     UUID NOT NULL,
    statement_date      DATE NOT NULL,
    event_type          VARCHAR(24) NOT NULL,
    from_certificate_id UUID,
    to_certificate_id   UUID NOT NULL,
    run_id              UUID NOT NULL,
    request_id          UUID,
    actor               VARCHAR(255) NOT NULL,
    occurred_at         TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT effective_run_certificate_history_type CHECK (event_type IN ('CERTIFIED', 'AMENDMENT_STARTED', 'PROMOTED'))
);

CREATE INDEX IF NOT EXISTS idx_effective_run_certificate_history ON effective_run_certificate_history (tenant_id, bank_account_id, statement_date, occurred_at);

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['effective_run_certificates','effective_run_certificate_history'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_policy ON %I', t);
        EXECUTE format($p$CREATE POLICY tenant_isolation_policy ON %I FOR ALL
            USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID)$p$, t);
    END LOOP;
END $$;

CREATE OR REPLACE FUNCTION guard_effective_run_certificate() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    cert RECORD;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'effective_run_certificates are never deleted: the pointer only moves' USING ERRCODE = '23514';
    END IF;

    IF TG_OP = 'INSERT' THEN
        SELECT c.run_id, c.tenant_id, c.bank_account_id, c.statement_date INTO cert
          FROM reconciliation_certificates c WHERE c.certificate_id = NEW.certificate_id;
        IF cert.run_id IS DISTINCT FROM NEW.run_id OR cert.tenant_id IS DISTINCT FROM NEW.tenant_id
           OR cert.bank_account_id IS DISTINCT FROM NEW.bank_account_id OR cert.statement_date IS DISTINCT FROM NEW.statement_date THEN
            RAISE EXCEPTION 'effective_run_certificates: the pointer must name a certificate of its own run, account and date'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF (NEW.tenant_id, NEW.legal_entity_id, NEW.bank_account_id, NEW.statement_date, NEW.created_at)
       IS DISTINCT FROM (OLD.tenant_id, OLD.legal_entity_id, OLD.bank_account_id, OLD.statement_date, OLD.created_at) THEN
        RAISE EXCEPTION 'effective_run_certificates: the scope is immutable' USING ERRCODE = '23514';
    END IF;
    IF NEW.version <> OLD.version + 1 THEN
        RAISE EXCEPTION 'effective_run_certificates: version must advance by one' USING ERRCODE = '23514';
    END IF;

    IF OLD.state = 'EFFECTIVE' AND NEW.state = 'AMENDMENT_PENDING' THEN
        -- The prior certificate is kept exactly as issued.
        IF (NEW.run_id, NEW.certificate_id) IS DISTINCT FROM (OLD.run_id, OLD.certificate_id) THEN
            RAISE EXCEPTION 'effective_run_certificates: an amendment keeps the prior certificate as issued' USING ERRCODE = '23514';
        END IF;
    ELSIF OLD.state = 'AMENDMENT_PENDING' AND NEW.state = 'AMENDMENT_PENDING' THEN
        -- Only attaching the governed request, once.
        IF (NEW.run_id, NEW.certificate_id, NEW.successor_run_id) IS DISTINCT FROM (OLD.run_id, OLD.certificate_id, OLD.successor_run_id)
           OR OLD.amendment_request_id IS NOT NULL THEN
            RAISE EXCEPTION 'effective_run_certificates: a pending amendment can only have its request attached once' USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.state = 'EFFECTIVE' THEN
        -- Promotion (or re-certification): the new pointer must name a CERTIFIED run's own certificate.
        SELECT c.run_id, c.tenant_id, c.bank_account_id, c.statement_date, r.status AS run_status INTO cert
          FROM reconciliation_certificates c JOIN reconciliation_runs r ON r.run_id = c.run_id
         WHERE c.certificate_id = NEW.certificate_id;
        IF cert.run_id IS DISTINCT FROM NEW.run_id OR cert.tenant_id IS DISTINCT FROM NEW.tenant_id
           OR cert.bank_account_id IS DISTINCT FROM NEW.bank_account_id OR cert.statement_date IS DISTINCT FROM NEW.statement_date
           OR cert.run_status IS DISTINCT FROM 'CERTIFIED' THEN
            RAISE EXCEPTION 'effective_run_certificates: a promotion must name the CERTIFIED run''s own certificate' USING ERRCODE = '23514';
        END IF;
        IF NEW.certificate_id = OLD.certificate_id THEN
            RAISE EXCEPTION 'effective_run_certificates: a promotion must change the certificate' USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'effective_run_certificates: % -> % is not allowed', OLD.state, NEW.state USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_effective_run_certificate ON effective_run_certificates;
CREATE TRIGGER trg_guard_effective_run_certificate BEFORE INSERT OR UPDATE OR DELETE ON effective_run_certificates
    FOR EACH ROW EXECUTE FUNCTION guard_effective_run_certificate();

CREATE OR REPLACE FUNCTION guard_effective_run_certificate_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'effective_run_certificate_history is append-only evidence' USING ERRCODE = '23514';
END $$;

DROP TRIGGER IF EXISTS trg_guard_effective_run_certificate_history ON effective_run_certificate_history;
CREATE TRIGGER trg_guard_effective_run_certificate_history BEFORE UPDATE OR DELETE ON effective_run_certificate_history
    FOR EACH ROW EXECUTE FUNCTION guard_effective_run_certificate_history();

-- Existing CERTIFIED, non-superseded run-based certificates get their EFFECTIVE pointer (no row is validated or changed).
INSERT INTO effective_run_certificates (tenant_id, legal_entity_id, bank_account_id, statement_date, run_id, certificate_id, state)
SELECT DISTINCT ON (r.tenant_id, r.bank_account_id, r.statement_date)
       r.tenant_id, r.legal_entity_id, r.bank_account_id, r.statement_date, r.run_id, c.certificate_id, 'EFFECTIVE'
  FROM reconciliation_runs r
  JOIN reconciliation_certificates c ON c.run_id = r.run_id AND c.tenant_id = r.tenant_id
 WHERE r.status = 'CERTIFIED' AND r.superseded_by_run_id IS NULL
 ORDER BY r.tenant_id, r.bank_account_id, r.statement_date, c.certified_at DESC
ON CONFLICT DO NOTHING;

COMMIT;
