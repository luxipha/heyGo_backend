-- The gateway records when the driver tapped Accept, while the offer is live.
-- Trip-service judges the offer window by this time, not by when the queued
-- accept command arrives, so a slow queue cannot expire an in-time accept.
ALTER TABLE driver_assignments ADD COLUMN accept_requested_at TIMESTAMPTZ;
