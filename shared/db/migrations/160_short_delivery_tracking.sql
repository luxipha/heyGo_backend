-- Short bearer aliases remain separate from readable booking references.
-- Only hashes are stored; aliases are derived from encrypted random originals.
ALTER TABLE delivery_jobs ADD COLUMN short_tracking_hash BYTEA CHECK(short_tracking_hash IS NULL OR octet_length(short_tracking_hash)=32);
CREATE UNIQUE INDEX delivery_short_tracking_unique ON delivery_jobs(short_tracking_hash) WHERE short_tracking_hash IS NOT NULL;
