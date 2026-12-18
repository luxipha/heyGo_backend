-- Preserve the actual Driver acceptance time for the Rider timeline.
-- Older bookings intentionally remain null rather than inventing a timestamp.
ALTER TABLE interstate_bookings ADD COLUMN accepted_at TIMESTAMPTZ;
