CREATE TABLE delivery_package_uploads (
 id UUID PRIMARY KEY,owner_id UUID NOT NULL REFERENCES users(id),object_key TEXT NOT NULL UNIQUE,
 content_type TEXT NOT NULL CHECK(content_type IN('image/jpeg','image/png')),size_bytes INT NOT NULL CHECK(size_bytes BETWEEN 1 AND 8388608),
 expires_at TIMESTAMPTZ NOT NULL,created_at TIMESTAMPTZ NOT NULL DEFAULT now(),verified_at TIMESTAMPTZ
);
CREATE INDEX delivery_package_upload_owner ON delivery_package_uploads(owner_id,created_at DESC);
