-- Destroys the parties, workstreams and spend links recorded since 000025.
DROP TABLE IF EXISTS legal_matter_workstream_history;
DROP TABLE IF EXISTS legal_matter_workstream_notes;
DROP TABLE IF EXISTS legal_matter_workstreams;
DROP TABLE IF EXISTS legal_matter_spend_links;
DROP TABLE IF EXISTS legal_matter_parties;
DROP FUNCTION IF EXISTS legal_matter_work_guard();
