-- Tracker ID-06: CreateRun claims an Idempotency-Key. A retry after a lost response returns the run the first attempt
-- created, instead of a 409 "authorization already used by another run" for the caller's own run.
CREATE TABLE command_idempotency (
    tenant_id       UUID         NOT NULL,
    idempotency_key VARCHAR(255) NOT NULL CHECK (idempotency_key <> ''),
    command         VARCHAR(64)  NOT NULL,
    request_hash    CHAR(64)     NOT NULL,
    run_id          UUID         NOT NULL REFERENCES payment_runs (run_id),
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, idempotency_key)
);

ALTER TABLE command_idempotency ENABLE ROW LEVEL SECURITY;
ALTER TABLE command_idempotency FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON command_idempotency
    USING (tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id::text = NULLIF(current_setting('app.tenant_id', true), ''));

-- A claim is evidence that a key was used; it is never changed or removed.
CREATE OR REPLACE FUNCTION command_idempotency_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'command_idempotency is append-only';
END $$;
CREATE TRIGGER trg_command_idempotency_append_only BEFORE UPDATE OR DELETE ON command_idempotency
    FOR EACH ROW EXECUTE FUNCTION command_idempotency_append_only();
