-- Reverse of 000003_notifications. This DESTROYS the record of which notices were owed
-- and sent. Run it only on a database where that does not matter.
DROP TABLE IF EXISTS workforce_notifications;
