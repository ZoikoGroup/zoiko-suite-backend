-- 000012 down: refused while an event is still unpublished (it would be lost) or a RESOLUTION_CERTIFICATION switch is
-- open or recorded (the narrower class constraint could not be re-applied, and a rollback must never silently release one).
DO $$
BEGIN
    IF to_regclass('outbox_events') IS NOT NULL
       AND EXISTS (SELECT 1 FROM outbox_events WHERE published_at IS NULL) THEN
        RAISE EXCEPTION '000012 down refused: outbox_events still holds unpublished events; let the relay drain or redrive them first';
    END IF;
    IF to_regclass('legal_containment_switches') IS NOT NULL
       AND EXISTS (SELECT 1 FROM legal_containment_switches WHERE command_class = 'RESOLUTION_CERTIFICATION') THEN
        RAISE EXCEPTION '000012 down refused: RESOLUTION_CERTIFICATION containment switches exist; they cannot be dropped silently';
    END IF;
END
$$;
BEGIN;
ALTER TABLE legal_containment_switches DROP CONSTRAINT IF EXISTS ck_containment_class;
ALTER TABLE legal_containment_switches ADD CONSTRAINT ck_containment_class
    CHECK (command_class IN ('VOTING_INITIATION','VOTE_CAST'));
DROP TABLE IF EXISTS outbox_events;
COMMIT;
