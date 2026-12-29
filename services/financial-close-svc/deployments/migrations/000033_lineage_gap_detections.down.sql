-- Migration 000033 down. Refused while any gap detection is recorded: the rows are audit evidence of reported gaps, and
-- without them a later rebuild would report every one of those gaps again.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM lineage_gap_detections) THEN
        RAISE EXCEPTION '000033 down refused: lineage gap detections are recorded';
    END IF;
END $$;
DROP TABLE IF EXISTS lineage_gap_detections;
