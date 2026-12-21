-- One short-lived trip selection per verified phone identity. This holds no seats.
CREATE TABLE interstate_link_intents (
    user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    id uuid NOT NULL UNIQUE,
    trip_id uuid NOT NULL REFERENCES interstate_trips(id) ON DELETE CASCADE,
    phone_hash text NOT NULL,
    seats integer NOT NULL CHECK (seats BETWEEN 1 AND 6),
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT NOW()
);
