-- Use the shared readable reference generator for each passenger booking.
-- UUIDs remain the identifiers used for ownership and lifecycle operations.
ALTER TABLE interstate_bookings ADD COLUMN booking_reference text NOT NULL DEFAULT next_booking_reference();
CREATE UNIQUE INDEX interstate_bookings_reference_unique ON interstate_bookings (lower(booking_reference));
