-- Preserve v1 short hashes for previously shared case-sensitive aliases.
ALTER TABLE delivery_jobs ADD COLUMN readable_tracking_hash BYTEA CHECK(readable_tracking_hash IS NULL OR octet_length(readable_tracking_hash)=32);
CREATE UNIQUE INDEX delivery_readable_tracking_unique ON delivery_jobs(readable_tracking_hash) WHERE readable_tracking_hash IS NOT NULL;
