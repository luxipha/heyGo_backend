CREATE TABLE rider_profile_photos (
    rider_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    upload_id UUID NOT NULL REFERENCES support_uploads(id),
    storage_key TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
