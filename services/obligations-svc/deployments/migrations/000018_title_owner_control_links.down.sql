-- 000018_title_owner_control_links.down.sql
-- Removes the control links and the title / description / owner attributes.
-- obligations_refuse_delete() belongs to 000016 and is left in place.

BEGIN;

DROP TABLE IF EXISTS obligation_control_links;
DROP FUNCTION IF EXISTS obligation_control_links_end_once();

DROP INDEX IF EXISTS obligations_owner_idx;
ALTER TABLE obligations DROP CONSTRAINT IF EXISTS obligations_owner_not_blank;
ALTER TABLE obligations DROP CONSTRAINT IF EXISTS obligations_title_not_blank;
ALTER TABLE obligations DROP COLUMN IF EXISTS owner_principal_id;
ALTER TABLE obligations DROP COLUMN IF EXISTS description;
ALTER TABLE obligations DROP COLUMN IF EXISTS title;

COMMIT;
