-- One verification for every partner: car, motorbike and bicycle.
--
-- The vehicle type is the partner's own choice in logistics_partner_profiles
-- (no profile means a car). The existing checklist, settings and Admin approval
-- are reused; only the items change with the vehicle type. Delivery readiness
-- now follows the normal approval instead of the separate per-market logistics
-- policy/review, which is left in place but no longer consulted.

CREATE FUNCTION driver_vehicle_kind(owner UUID) RETURNS TEXT LANGUAGE SQL STABLE AS $$
 SELECT COALESCE((SELECT wheel_type FROM logistics_partner_profiles WHERE driver_id=owner),'car')
$$;

-- Requirement settings per vehicle type. Car rows keep their current values.
ALTER TABLE driver_requirement_config ADD COLUMN vehicle_type TEXT NOT NULL DEFAULT 'car'
 CHECK (vehicle_type IN ('car','motorcycle','bicycle'));
ALTER TABLE driver_requirement_config DROP CONSTRAINT driver_requirement_config_pkey;
ALTER TABLE driver_requirement_config ADD PRIMARY KEY (vehicle_type, type);
ALTER TABLE driver_requirement_config ALTER COLUMN vehicle_type DROP DEFAULT;

INSERT INTO driver_requirement_config(vehicle_type, type, mode) VALUES
 ('motorcycle','vehicle_license','required'),
 ('motorcycle','auto_insurance','required'),
 ('motorcycle','roadworthiness','optional'),
 ('motorcycle','hackney_permit','off'),
 ('motorcycle','vehicle_inspection','required'),
 ('bicycle','vehicle_license','off'),
 ('bicycle','auto_insurance','off'),
 ('bicycle','roadworthiness','off'),
 ('bicycle','hackney_permit','off'),
 ('bicycle','vehicle_inspection','required');

CREATE OR REPLACE FUNCTION requirement_enforced(owner_id UUID, kind TEXT) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT COALESCE((
  SELECT c.mode='required' AND NOT (
   c.required_since IS NOT NULL
   AND COALESCE((SELECT u.created_at FROM users u WHERE u.id=owner_id), NOW()) < c.required_since
   AND NOW() < c.required_since + make_interval(days => c.grace_days))
  FROM driver_requirement_config c WHERE c.type=kind AND c.vehicle_type=driver_vehicle_kind(owner_id)), FALSE)
$$;

-- Two-wheel inspection photos: number plate and delivery box/bag.
ALTER TABLE vehicle_photo_uploads_records DROP CONSTRAINT vehicle_photo_uploads_angle_check;
ALTER TABLE vehicle_photo_uploads_records ADD CONSTRAINT vehicle_photo_uploads_angle_check
 CHECK (angle IN ('front','rear','left','right','front_interior','rear_interior','vin','walkaround','plate','delivery_box'));
ALTER TABLE driver_vehicle_photos_records DROP CONSTRAINT driver_vehicle_photos_angle_check;
ALTER TABLE driver_vehicle_photos_records ADD CONSTRAINT driver_vehicle_photos_angle_check
 CHECK (angle IN ('front','rear','left','right','front_interior','rear_interior','vin','walkaround','plate','delivery_box'));

-- The packages tick on a car partner's application. Two-wheel partners only
-- carry packages, so their normal approval covers it and this stays 'none'.
-- Deliberately separate from driver_profiles.updated_at so that ticking or
-- unticking packages never invalidates the main approval.
ALTER TABLE driver_profiles
 ADD COLUMN packages_status TEXT NOT NULL DEFAULT 'none' CHECK (packages_status IN ('none','pending','approved','rejected')),
 ADD COLUMN packages_reason TEXT NOT NULL DEFAULT '' CHECK (length(packages_reason) <= 1000),
 ADD COLUMN packages_reviewed_by UUID,
 ADD COLUMN packages_reviewed_at TIMESTAMPTZ;

-- Car partners who already offer packages wait for the tick, unless they were
-- approved under the old delivery review.
UPDATE driver_profiles dp SET packages_status=CASE WHEN EXISTS(
  SELECT 1 FROM logistics_partner_reviews r WHERE r.driver_id=dp.driver_id AND r.status='approved') THEN 'approved' ELSE 'pending' END,
 packages_reviewed_at=CASE WHEN EXISTS(
  SELECT 1 FROM logistics_partner_reviews r WHERE r.driver_id=dp.driver_id AND r.status='approved') THEN NOW() END
FROM logistics_partner_profiles p
WHERE p.driver_id=dp.driver_id AND p.wheel_type='car' AND p.purpose IN ('packages','rides_and_packages');

-- The one approval, for every vehicle type: identity, an approved
-- application, a reviewed vehicle whose papers and inspection follow the
-- vehicle type's settings, and a licence unless it is a bicycle.
CREATE FUNCTION driver_partner_approved(owner UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT COALESCE((SELECT u.active AND (u.phone_verified_at IS NOT NULL AND COALESCE(u.phone_e164,'')<>'') AND p.manual_verification_status='approved' AND p.admin_status='approved' AND p.admin_reviewed_at>=p.updated_at AND reviewed_vehicle_ready(u.id,selected_driver_vehicle(u.id))
  AND (driver_vehicle_kind(u.id)='bicycle' OR COALESCE((SELECT d.status='approved' AND (d.expires_at IS NULL OR d.expires_at>NOW()) AND p.admin_reviewed_at>=d.updated_at FROM driver_documents_records d WHERE d.driver_id=u.id AND d.type='driver_license' AND d.vehicle_id IS NULL ORDER BY d.submitted_at DESC,d.id DESC LIMIT 1),FALSE))
  FROM users u JOIN driver_profiles p ON p.driver_id=u.id WHERE u.id=owner),FALSE)
$$;

-- eligible_to_drive keeps its meaning everywhere it is read (passenger
-- matching, driver-to-driver referral rewards, Hero onboarding): an approved
-- car. Motorbikes and bicycles never become passenger drivers; their approval
-- is reached through driver_delivery_approved below. Cars are unchanged.
CREATE OR REPLACE VIEW driver_eligibility AS SELECT u.id AS driver_id,u.active AND (u.phone_verified_at IS NOT NULL AND COALESCE(u.phone_e164,'')<>'') AND p.manual_verification_status='approved' AND p.admin_status='approved' AND p.admin_reviewed_at>=p.updated_at AND reviewed_vehicle_ready(u.id,selected_driver_vehicle(u.id)) AND COALESCE((SELECT d.status='approved' AND (d.expires_at IS NULL OR d.expires_at>NOW()) AND p.admin_reviewed_at>=d.updated_at FROM driver_documents_records d WHERE d.driver_id=u.id AND d.type='driver_license' AND d.vehicle_id IS NULL ORDER BY d.submitted_at DESC,d.id DESC LIMIT 1),FALSE) AND driver_vehicle_kind(u.id)='car' AS eligible_to_drive FROM users u JOIN driver_profiles p ON p.driver_id=u.id;

-- Delivery approval now follows the one approval: the partner chose packages,
-- is approved, and (for a car) staff ticked packages. Location-independent;
-- dispatch still enforces market, GPS, balance and capacity.
CREATE OR REPLACE FUNCTION driver_delivery_approved(owner UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT EXISTS(
  SELECT 1 FROM logistics_partner_profiles p
  JOIN driver_profiles dp ON dp.driver_id=p.driver_id
  WHERE p.driver_id=owner AND p.purpose IN ('packages','rides_and_packages')
   AND (p.wheel_type<>'car' OR dp.packages_status='approved'))
 AND driver_partner_approved(owner)
$$;

CREATE OR REPLACE FUNCTION logistics_partner_ready(owner UUID, market TEXT) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT market IS NOT NULL AND driver_delivery_approved(owner)
$$;
