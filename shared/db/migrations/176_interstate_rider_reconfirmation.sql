-- A pre-departure attendance response; booking confirmation remains Driver-owned.
ALTER TABLE interstate_bookings ADD COLUMN reconfirmed_at TIMESTAMPTZ;
