-- Reverts 000035: drops the work item completion columns.
ALTER TABLE work_items
    DROP COLUMN IF EXISTS completed_at,
    DROP COLUMN IF EXISTS completed_by,
    DROP COLUMN IF EXISTS completion_data,
    DROP COLUMN IF EXISTS bulk_safe;
