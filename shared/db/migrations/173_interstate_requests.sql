-- Bind app requests to their authenticated owner; legacy bookings keep phone matching.
ALTER TABLE interstate_bookings ADD COLUMN rider_id UUID REFERENCES users(id);
CREATE UNIQUE INDEX interstate_one_active_request ON interstate_bookings(trip_id,rider_id)
 WHERE rider_id IS NOT NULL AND status IN ('requested','confirmed');
