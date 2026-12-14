-- Migration: 000024_bank_match_groups.down.sql
--
-- Back-filled groups can be rebuilt from the line columns, but a group made after this migration (a rejection, a
-- reversal, a confirmed match's decision) exists only here. Rolling back would destroy that evidence, so this refuses
-- while any exists.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM bank_match_groups WHERE source = 'live') THEN
        RAISE EXCEPTION 'refusing to roll back 000024: match groups created since the migration exist';
    END IF;
END $$;

DROP FUNCTION IF EXISTS backfill_bank_match_groups();
DROP TABLE IF EXISTS bank_match_group_book_items;
DROP TABLE IF EXISTS bank_match_group_bank_items;
DROP TABLE IF EXISTS bank_match_groups;
DROP FUNCTION IF EXISTS guard_bank_match_item();
DROP FUNCTION IF EXISTS release_bank_match_group();
DROP FUNCTION IF EXISTS guard_bank_match_group();

COMMIT;
