-- LEG-02: the officer term sweep announces an appointment whose scheduled end of term has passed
-- (office_appointment.term_expired). It changes no status: an appointment's stored status moves only by a recorded
-- act, and EXPIRED is derived on read. The notice is written once per appointment as a TERM_EXPIRED history row.
--
-- It crosses tenants only to FIND appointments due a notice, through these SELECT-only policies (the sweep names
-- itself with app.officer_sweep). Each notice is recorded in a transaction scoped to that appointment's tenant.
BEGIN;

DROP POLICY IF EXISTS officer_appointments_sweep_scan ON officer_appointments;
CREATE POLICY officer_appointments_sweep_scan ON officer_appointments FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.officer_sweep', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS officer_events_sweep_scan ON officer_appointment_events;
CREATE POLICY officer_events_sweep_scan ON officer_appointment_events FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.officer_sweep', true), ''), 'false') = 'true');

CREATE INDEX IF NOT EXISTS idx_officer_appointments_sweep ON officer_appointments (term_end) WHERE status = 'APPOINTED' AND term_end IS NOT NULL;

COMMIT;
