-- LEG-09: an INTAKE state for legal matters.
--
-- A matter can be opened as an intake request: a matter someone has asked legal to take on, not yet accepted.
-- Accepting it moves it to OPEN; declining it closes it, and the reason is kept as its close basis. While it is
-- INTAKE it cannot be paused, settled or closed directly, and assigning counsel does not activate it.

ALTER TABLE legal_matters DROP CONSTRAINT IF EXISTS ck_matter_status;
ALTER TABLE legal_matters ADD CONSTRAINT ck_matter_status CHECK (status IN ('INTAKE','OPEN','ACTIVE','SETTLING','ON_HOLD','CLOSED','ARCHIVED'));
