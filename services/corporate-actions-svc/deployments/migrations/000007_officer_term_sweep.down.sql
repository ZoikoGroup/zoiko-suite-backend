BEGIN;
DROP INDEX IF EXISTS idx_officer_appointments_sweep;
DROP POLICY IF EXISTS officer_events_sweep_scan ON officer_appointment_events;
DROP POLICY IF EXISTS officer_appointments_sweep_scan ON officer_appointments;
COMMIT;
