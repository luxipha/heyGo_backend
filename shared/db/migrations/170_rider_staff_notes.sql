CREATE TABLE IF NOT EXISTS rider_staff_notes (
 id UUID PRIMARY KEY,
 rider_id UUID NOT NULL REFERENCES users(id),
 actor_id UUID NOT NULL REFERENCES admin_users(id),
 kind TEXT NOT NULL CHECK(kind IN ('internal','payment','risk')),
 body TEXT NOT NULL CHECK(length(btrim(body)) BETWEEN 5 AND 4000),
 risk_level TEXT CHECK(risk_level IN ('low','medium','high')),
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 CHECK((kind='risk')=(risk_level IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS rider_staff_notes_history ON rider_staff_notes(rider_id,created_at DESC,id DESC);
