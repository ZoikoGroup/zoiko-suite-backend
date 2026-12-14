-- Migration: 000020_reconciling_items.down.sql
--
-- Dropping reconciling items destroys the authority behind every certificate that relied on one, and the aging of
-- open outstanding items. So this refuses while any item exists.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM reconciling_items) THEN
        RAISE EXCEPTION 'refusing to drop reconciling items: declared items and their history are evidence';
    END IF;
END $$;

ALTER TABLE reconciliation_certificates
    DROP COLUMN IF EXISTS approved_reconciling_item_amount,
    DROP COLUMN IF EXISTS approved_reconciling_item_count;

DROP TRIGGER IF EXISTS trg_reject_reconciling_item_transition_mutation ON reconciling_item_transitions;
DROP FUNCTION IF EXISTS reject_reconciling_item_transition_mutation();
DROP TABLE IF EXISTS reconciling_item_transitions;

DROP TRIGGER IF EXISTS trg_guard_reconciling_item_mutation ON reconciling_items;
DROP FUNCTION IF EXISTS guard_reconciling_item_mutation();
DROP TABLE IF EXISTS reconciling_items;

COMMIT;
