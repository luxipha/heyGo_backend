ALTER TABLE interstate_bookings ADD COLUMN IF NOT EXISTS cancellation_reason TEXT NOT NULL DEFAULT '';
