-- Migration 000033: ACC-18 records the lineage gaps it has detected (tracker PC-03g, SPEC_DEVIATIONS B39).
--
-- RebuildLineageProjection publishes LineageGapDetected for each posted journal it finds without a lineage edge. A gap
-- is detected once: this table is the memory of which gaps were already reported, so a later rebuild (or one running at
-- the same time) that sees the same gap publishes nothing more. The detection is inserted with ON CONFLICT DO NOTHING in
-- the transaction that enqueues the event, so the row and the event exist together or not at all.
--
-- Append-only evidence: an edge recorded later closes the gap in the projection but does not erase the fact that it was
-- detected. The reject function is 000014's.
CREATE TABLE lineage_gap_detections (
    tenant_id                  VARCHAR(255) NOT NULL,
    legal_entity_id            VARCHAR(255) NOT NULL,
    from_type                  VARCHAR(64)  NOT NULL,
    from_id                    VARCHAR(255) NOT NULL,
    journal_id                 VARCHAR(255) NOT NULL,
    detected_at                TIMESTAMP WITH TIME ZONE NOT NULL,
    detected_by_principal_id   VARCHAR(255) NOT NULL,
    PRIMARY KEY (tenant_id, from_type, from_id, journal_id)
);

CREATE TRIGGER trg_reject_gap_detection_update
    BEFORE UPDATE ON lineage_gap_detections
    FOR EACH ROW EXECUTE FUNCTION reject_lineage_verification_mutation();
CREATE TRIGGER trg_reject_gap_detection_delete
    BEFORE DELETE ON lineage_gap_detections
    FOR EACH ROW EXECUTE FUNCTION reject_lineage_verification_mutation();

ALTER TABLE lineage_gap_detections ENABLE ROW LEVEL SECURITY;
ALTER TABLE lineage_gap_detections FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON lineage_gap_detections
    FOR ALL USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

CREATE INDEX idx_lineage_gap_detections_entity ON lineage_gap_detections (tenant_id, legal_entity_id);
