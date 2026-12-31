-- Migration 000035: work item completion data and bulk safety (28 Dec 2026).
--
-- R-001 4.2: completion is typed against the item's completion schema, and
-- bulk actions are restricted to explicitly bulk-safe work. Until now the
-- service had nowhere to keep either: completing an item wrote its
-- completion data over completion_schema, and bulk_safe on create was
-- accepted and dropped, so bulk-complete closed any item.
--
-- Additive only. Items completed before this migration had their schema
-- replaced by their completion data; that value is copied into
-- completion_data so readers find it where it belongs (completion_schema
-- itself is left as it is: the original schema is not recoverable).

ALTER TABLE work_items
    ADD COLUMN IF NOT EXISTS bulk_safe boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS completion_data jsonb,
    ADD COLUMN IF NOT EXISTS completed_by text,
    ADD COLUMN IF NOT EXISTS completed_at timestamptz;

UPDATE work_items
   SET completion_data = completion_schema
 WHERE state = 'COMPLETED' AND completion_data IS NULL AND completion_schema IS NOT NULL;
