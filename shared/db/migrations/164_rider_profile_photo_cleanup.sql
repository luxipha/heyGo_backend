ALTER TABLE support_uploads ADD COLUMN use_case TEXT NOT NULL DEFAULT 'support'
    CHECK (use_case IN ('support', 'rider_profile_photo'));
UPDATE support_uploads SET use_case='rider_profile_photo'
WHERE id IN (SELECT upload_id FROM rider_profile_photos);
