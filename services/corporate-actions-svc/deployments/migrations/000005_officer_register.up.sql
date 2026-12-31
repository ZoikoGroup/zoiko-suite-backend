-- LEG-02 Director / Officer Register (ZoikoSuite Legal, Corporate Governance & Contract Lifecycle spec, s4).
--
-- An appointment is a statutory office relationship. It is NOT an IAM role: nothing here grants application access.
-- The stored status is the lifecycle step reached; whether an appointment is ACTIVE or EXPIRED at a date is derived
-- from its dates and never stored. Every transition is written to an append-only event history, so resignation or
-- removal never deletes the tenure that came before it. A registry filing is its own record: late filing does not
-- change when the office took effect.

CREATE TABLE IF NOT EXISTS officer_appointments (
    appointment_id   TEXT        NOT NULL,
    tenant_id        TEXT        NOT NULL,
    legal_entity_id  TEXT        NOT NULL,
    -- ORG identity of the person. Carried as given: the ORG party service is not integrated, so it is unverified.
    person_id        TEXT        NOT NULL,
    office_category  TEXT        NOT NULL,
    office_title     TEXT        NOT NULL,
    status           TEXT        NOT NULL DEFAULT 'PROPOSED',
    term_start       DATE        NOT NULL,
    term_end         DATE,
    -- Governance basis (a passed LEG-04 resolution) and the officer's consent evidence.
    resolution_id    TEXT,
    consent_ref      TEXT,
    -- How and when the office actually ended, if it did.
    ended_on         DATE,
    end_basis        TEXT,
    end_reason       TEXT,
    end_resolution_id TEXT,
    end_evidence_ref TEXT,
    created_by       TEXT        NOT NULL,
    approved_by      TEXT,
    approved_at      TIMESTAMPTZ,
    appointed_by     TEXT,
    appointed_at     TIMESTAMPTZ,
    ended_by         TEXT,
    ended_recorded_at TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (appointment_id, tenant_id),
    CONSTRAINT ck_officer_category CHECK (office_category IN ('DIRECTOR', 'OFFICER')),
    CONSTRAINT ck_officer_status CHECK (status IN ('PROPOSED', 'APPROVED', 'APPOINTED', 'RESIGNED', 'REMOVED')),
    CONSTRAINT ck_officer_term CHECK (term_end IS NULL OR term_end >= term_start),
    CONSTRAINT ck_officer_end_after_start CHECK (ended_on IS NULL OR ended_on >= term_start),
    CONSTRAINT ck_officer_end_basis CHECK (end_basis IS NULL OR end_basis IN ('RESIGNATION', 'REMOVAL')),
    CONSTRAINT ck_officer_ended_consistent CHECK (
        (status IN ('RESIGNED', 'REMOVED')) = (ended_on IS NOT NULL AND end_basis IS NOT NULL)
    )
);
CREATE INDEX IF NOT EXISTS idx_officer_entity ON officer_appointments (tenant_id, legal_entity_id, status);
CREATE INDEX IF NOT EXISTS idx_officer_person ON officer_appointments (tenant_id, person_id);

CREATE TABLE IF NOT EXISTS officer_appointment_events (
    event_id       TEXT        NOT NULL,
    tenant_id      TEXT        NOT NULL,
    appointment_id TEXT        NOT NULL,
    event_type     TEXT        NOT NULL,
    actor_id       TEXT        NOT NULL,
    detail         JSONB       NOT NULL DEFAULT '{}'::jsonb,
    occurred_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, tenant_id),
    CONSTRAINT fk_officer_event_appt FOREIGN KEY (appointment_id, tenant_id) REFERENCES officer_appointments (appointment_id, tenant_id)
);
CREATE INDEX IF NOT EXISTS idx_officer_events_appt ON officer_appointment_events (tenant_id, appointment_id, occurred_at);

CREATE TABLE IF NOT EXISTS officer_filings (
    filing_id      TEXT        NOT NULL,
    tenant_id      TEXT        NOT NULL,
    appointment_id TEXT        NOT NULL,
    filing_type    TEXT        NOT NULL,
    -- The registry's receipt reference, as supplied. No registry adapter is connected, so it is not verified.
    receipt_ref    TEXT        NOT NULL,
    filed_on       DATE        NOT NULL,
    recorded_by    TEXT        NOT NULL,
    recorded_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (filing_id, tenant_id),
    CONSTRAINT fk_officer_filing_appt FOREIGN KEY (appointment_id, tenant_id) REFERENCES officer_appointments (appointment_id, tenant_id),
    CONSTRAINT ck_officer_filing_type CHECK (filing_type IN ('APPOINTMENT', 'CESSATION'))
);
CREATE INDEX IF NOT EXISTS idx_officer_filings_appt ON officer_filings (tenant_id, appointment_id);

CREATE OR REPLACE FUNCTION officer_register_guard() RETURNS trigger AS $$
BEGIN
    IF TG_TABLE_NAME = 'officer_appointments' THEN
        IF TG_OP = 'DELETE' THEN
            RAISE EXCEPTION 'officer_appointments is append-only: tenure history is never deleted';
        END IF;
        IF NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
           OR NEW.person_id IS DISTINCT FROM OLD.person_id
           OR NEW.office_category IS DISTINCT FROM OLD.office_category
           OR NEW.office_title IS DISTINCT FROM OLD.office_title
           OR NEW.term_start IS DISTINCT FROM OLD.term_start
           OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
            RAISE EXCEPTION 'officer_appointments: who, where, what office and the start of term cannot be edited';
        END IF;
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_officer_appointments_guard ON officer_appointments;
CREATE TRIGGER trg_officer_appointments_guard BEFORE UPDATE OR DELETE ON officer_appointments
    FOR EACH ROW EXECUTE FUNCTION officer_register_guard();
DROP TRIGGER IF EXISTS trg_officer_events_guard ON officer_appointment_events;
CREATE TRIGGER trg_officer_events_guard BEFORE UPDATE OR DELETE ON officer_appointment_events
    FOR EACH ROW EXECUTE FUNCTION officer_register_guard();
DROP TRIGGER IF EXISTS trg_officer_filings_guard ON officer_filings;
CREATE TRIGGER trg_officer_filings_guard BEFORE UPDATE OR DELETE ON officer_filings
    FOR EACH ROW EXECUTE FUNCTION officer_register_guard();

ALTER TABLE officer_appointments ENABLE ROW LEVEL SECURITY;
ALTER TABLE officer_appointments FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS officer_appointments_tenant_isolation ON officer_appointments;
CREATE POLICY officer_appointments_tenant_isolation ON officer_appointments FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE officer_appointment_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE officer_appointment_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS officer_events_tenant_isolation ON officer_appointment_events;
CREATE POLICY officer_events_tenant_isolation ON officer_appointment_events FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

ALTER TABLE officer_filings ENABLE ROW LEVEL SECURITY;
ALTER TABLE officer_filings FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS officer_filings_tenant_isolation ON officer_filings;
CREATE POLICY officer_filings_tenant_isolation ON officer_filings FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
