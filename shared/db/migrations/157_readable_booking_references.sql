-- Stable, unique eight-character references for rides and deliveries.
-- A permuted sequence avoids collisions and obvious sequential references.
-- These are display references, never tracking capabilities or custody codes.
CREATE SEQUENCE booking_reference_seq MINVALUE 0 MAXVALUE 99999999 START 0 NO CYCLE;
CREATE FUNCTION next_booking_reference() RETURNS text LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  n bigint := (nextval('booking_reference_seq') * 15485863 + 32452843) % 100000000;
  consonants text := 'bcdfghjklmnprstvwxyz';
  vowels text := 'aeiou';
  result text := '';
  digits text := lpad((n % 100)::text, 2, '0');
BEGIN
  n := n / 100;
  FOR i IN 1..3 LOOP
    result := substr(consonants, ((n % 100) / 5)::int + 1, 1)
      || substr(vowels, (n % 5)::int + 1, 1) || result;
    n := n / 100;
  END LOOP;
  RETURN upper(substr(result,1,1)) || substr(result,2) || digits;
END $$;
ALTER TABLE trips ADD COLUMN booking_reference text NOT NULL DEFAULT next_booking_reference();
CREATE UNIQUE INDEX trips_booking_reference_unique ON trips (lower(booking_reference));
