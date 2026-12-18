ALTER TABLE interstate_trips ADD COLUMN from_place JSONB, ADD COLUMN to_place JSONB;
CREATE TABLE driver_interstate_places (
 driver_id UUID NOT NULL REFERENCES users(id),
 city TEXT NOT NULL,
 place_id TEXT NOT NULL,
 place JSONB NOT NULL,
 used_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 PRIMARY KEY(driver_id,city,place_id)
);
CREATE INDEX driver_interstate_places_recent ON driver_interstate_places(driver_id,city,used_at DESC);
