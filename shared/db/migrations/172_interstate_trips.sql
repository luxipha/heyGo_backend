-- Interstate trips beta (December 2026). A driver posts seats on a trip
-- between Lagos and another city, adds the bookings themselves, and riders pay
-- the driver cash. heyGo moves no money and charges no cancellation fee.
--
-- Settings ride on the existing scheduled ride policy, so Admin keeps one
-- versioned record. The request timings are for rider seat requests, which
-- come after the beta; they are stored now so the defaults are in place.
ALTER TABLE scheduled_ride_policies
 ADD COLUMN interstate_enabled BOOLEAN NOT NULL DEFAULT FALSE,
 ADD COLUMN interstate_min_notice_minutes INT NOT NULL DEFAULT 720
  CHECK(interstate_min_notice_minutes BETWEEN 60 AND 10080),
 ADD COLUMN interstate_request_answer_minutes INT NOT NULL DEFAULT 120
  CHECK(interstate_request_answer_minutes BETWEEN 15 AND 1440),
 ADD COLUMN interstate_request_confirm_minutes INT NOT NULL DEFAULT 120
  CHECK(interstate_request_confirm_minutes BETWEEN 15 AND 1440);

CREATE TABLE interstate_trips (
 id UUID PRIMARY KEY,
 driver_id UUID NOT NULL REFERENCES users(id),
 vehicle_id UUID REFERENCES driver_vehicle_records(id),
 from_city TEXT NOT NULL CHECK(length(btrim(from_city)) BETWEEN 2 AND 40),
 to_city TEXT NOT NULL CHECK(length(btrim(to_city)) BETWEEN 2 AND 40),
 from_point TEXT NOT NULL CHECK(length(btrim(from_point)) BETWEEN 2 AND 120),
 to_point TEXT NOT NULL CHECK(length(btrim(to_point)) BETWEEN 2 AND 120),
 from_area TEXT NOT NULL DEFAULT '' CHECK(length(from_area) <= 120),
 to_area TEXT NOT NULL DEFAULT '' CHECK(length(to_area) <= 120),
 depart_at TIMESTAMPTZ NOT NULL,
 seats INT NOT NULL CHECK(seats BETWEEN 1 AND 6),
 price_naira INT NOT NULL CHECK(price_naira BETWEEN 1000 AND 1000000 AND price_naira % 500 = 0),
 status TEXT NOT NULL DEFAULT 'open' CHECK(status IN ('open','started','completed','cancelled')),
 -- Shown on the share page as taking bookings; the driver can switch it off.
 requests_open BOOLEAN NOT NULL DEFAULT TRUE,
 -- Shares /t/{code} with delivery tracking, whose codes are 12 or 15
 -- characters; interstate codes are 6 to 8 so the two never collide.
 share_code TEXT NOT NULL UNIQUE CHECK(share_code ~ '^[A-Z0-9]{6,8}$'),
 return_of_trip_id UUID REFERENCES interstate_trips(id),
 revision BIGINT NOT NULL DEFAULT 1,
 reminder_sent_at TIMESTAMPTZ,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 started_at TIMESTAMPTZ,
 completed_at TIMESTAMPTZ,
 cancelled_at TIMESTAMPTZ,
 CHECK(lower(btrim(from_city)) <> lower(btrim(to_city))),
 CHECK(status <> 'started' OR started_at IS NOT NULL),
 CHECK(status <> 'completed' OR completed_at IS NOT NULL),
 CHECK(status <> 'cancelled' OR cancelled_at IS NOT NULL)
);
-- One live trip per driver.
CREATE UNIQUE INDEX interstate_trips_one_live ON interstate_trips(driver_id) WHERE status IN ('open','started');
CREATE INDEX interstate_trips_driver_history ON interstate_trips(driver_id, created_at DESC);
CREATE INDEX interstate_trips_reminders ON interstate_trips(depart_at) WHERE status = 'open' AND reminder_sent_at IS NULL;

-- Bookings the driver adds. A booking belongs to whichever active rider has
-- the same verified phone number, now or after they sign up, so it is never
-- tied to an account at write time. Rider seat requests reuse this table later
-- (source 'rider' and the requested/accepted/declined/expired statuses).
CREATE TABLE interstate_bookings (
 id UUID PRIMARY KEY,
 trip_id UUID NOT NULL REFERENCES interstate_trips(id),
 name TEXT NOT NULL CHECK(length(btrim(name)) BETWEEN 1 AND 80),
 phone_e164 TEXT NOT NULL CHECK(phone_e164 ~ '^\+234[789][01][0-9]{8}$'),
 seats INT NOT NULL CHECK(seats BETWEEN 1 AND 6),
 note TEXT NOT NULL DEFAULT '' CHECK(length(note) <= 200),
 source TEXT NOT NULL DEFAULT 'driver' CHECK(source IN ('driver','rider')),
 status TEXT NOT NULL DEFAULT 'confirmed'
  CHECK(status IN ('confirmed','removed','cancelled','requested','accepted','declined','expired')),
 expires_at TIMESTAMPTZ,
 boarded_at TIMESTAMPTZ,
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 CHECK(boarded_at IS NULL OR status = 'confirmed')
);
CREATE INDEX interstate_bookings_trip ON interstate_bookings(trip_id, created_at, id);
CREATE INDEX interstate_bookings_phone ON interstate_bookings(phone_e164) WHERE status = 'confirmed';

CREATE TABLE interstate_trip_feedback (
 trip_id UUID PRIMARY KEY REFERENCES interstate_trips(id),
 driver_id UUID NOT NULL REFERENCES users(id),
 rating INT NOT NULL CHECK(rating BETWEEN 1 AND 3),
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A suspended partner cannot post a trip or start one. Cancelling and
-- finishing stay possible so riders are not left waiting.
CREATE OR REPLACE FUNCTION reject_suspended_partner_work() RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE owner UUID; blocked BOOLEAN;
BEGIN
 IF TG_TABLE_NAME='driver_assignments' THEN
  IF NEW.status NOT IN ('offered','accepted') OR (TG_OP='UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status AND NEW.driver_id IS NOT DISTINCT FROM OLD.driver_id) THEN RETURN NEW; END IF;
  owner:=NEW.driver_id;
 ELSIF TG_TABLE_NAME='scheduled_rides' THEN
  IF NEW.driver_id IS NULL OR (TG_OP='UPDATE' AND NEW.driver_id IS NOT DISTINCT FROM OLD.driver_id) THEN RETURN NEW; END IF;
  owner:=NEW.driver_id;
 ELSIF TG_TABLE_NAME='interstate_trips' THEN
  IF NEW.status NOT IN ('open','started') OR (TG_OP='UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status) THEN RETURN NEW; END IF;
  owner:=NEW.driver_id;
 ELSE
  IF NEW.claimed_driver_id IS NULL OR (TG_OP='UPDATE' AND NEW.claimed_driver_id IS NOT DISTINCT FROM OLD.claimed_driver_id) THEN RETURN NEW; END IF;
  owner:=NEW.claimed_driver_id;
 END IF;
 SELECT suspended INTO blocked FROM driver_profiles WHERE driver_id=owner FOR UPDATE;
 IF blocked THEN RAISE EXCEPTION 'Partner is suspended' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER suspension_interstate_guard BEFORE INSERT OR UPDATE ON interstate_trips FOR EACH ROW EXECUTE FUNCTION reject_suspended_partner_work();
