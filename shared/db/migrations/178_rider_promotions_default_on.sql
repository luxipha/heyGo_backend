-- New preferences default on; preserve all existing saved choices.
ALTER TABLE rider_notification_preferences ALTER COLUMN promotions SET DEFAULT TRUE;
