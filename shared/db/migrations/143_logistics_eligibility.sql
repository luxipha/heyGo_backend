-- Explicit market/wheel/purpose policy. No policy is enabled by this migration:
-- document requirements must be configured rather than inferred from car rides.
CREATE TABLE logistics_requirement_policies (
 version BIGSERIAL PRIMARY KEY,
 market_code TEXT NOT NULL CHECK(length(trim(market_code))>0),
 wheel_type TEXT NOT NULL CHECK(wheel_type IN('car','motorcycle','bicycle')),
 purpose TEXT NOT NULL CHECK(purpose IN('packages','rides_and_packages')),
 enabled BOOLEAN NOT NULL DEFAULT FALSE,
 required_documents TEXT[] NOT NULL DEFAULT '{}',
 created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 CHECK(wheel_type='car' OR purpose='packages'),
 CHECK(required_documents <@ ARRAY['driver_license','vehicle_license','roadworthiness','auto_insurance','hackney_permit','lasdri','lasrra_lag_id','vehicle_inspection']::TEXT[]),
 CHECK(array_position(required_documents,NULL) IS NULL)
);
CREATE INDEX logistics_policy_latest ON logistics_requirement_policies(market_code,wheel_type,purpose,version DESC);
CREATE TRIGGER logistics_policy_immutable BEFORE UPDATE OR DELETE ON logistics_requirement_policies FOR EACH ROW EXECUTE FUNCTION heroes_immutable_record();

CREATE TABLE logistics_partner_reviews (
 driver_id UUID NOT NULL REFERENCES users(id),
 policy_version BIGINT NOT NULL REFERENCES logistics_requirement_policies(version),
 profile_version BIGINT NOT NULL CHECK(profile_version>0),
 status TEXT NOT NULL CHECK(status IN('approved','rejected')),
 vehicle_id UUID REFERENCES driver_vehicle_records(id),
 reviewed_by UUID NOT NULL REFERENCES admin_users(id),
 reviewed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
 reason TEXT NOT NULL CHECK(length(trim(reason)) BETWEEN 1 AND 500),
 version BIGINT NOT NULL DEFAULT 1 CHECK(version>0),
 PRIMARY KEY(driver_id,policy_version)
);

-- Shared readiness gate for delivery dispatch. It deliberately does not change
-- driver_eligibility, which remains the passenger gate. Latest policy wins;
-- missing/disabled policy and approvals for old choices fail closed.
CREATE FUNCTION logistics_partner_ready(owner UUID, market TEXT) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT EXISTS(
 SELECT 1 FROM logistics_partner_profiles p
 JOIN users u ON u.id=p.driver_id
 JOIN driver_profiles identity ON identity.driver_id=u.id
 JOIN LATERAL (
  SELECT * FROM logistics_requirement_policies q
  WHERE q.market_code=market AND q.wheel_type=p.wheel_type AND q.purpose=p.purpose
  ORDER BY q.version DESC LIMIT 1
 ) policy ON policy.enabled
 JOIN logistics_partner_reviews review ON review.driver_id=u.id AND review.policy_version=policy.version
 WHERE u.id=owner AND u.active AND 'driver'=ANY(u.roles)
 AND u.phone_verified_at IS NOT NULL AND COALESCE(u.phone_e164,'')<>''
 AND identity.manual_verification_status='approved'
 AND review.status='approved' AND review.profile_version=p.version
 AND review.reviewed_at>=identity.updated_at
 AND review.vehicle_id IS NOT DISTINCT FROM selected_driver_vehicle(owner)
 AND (p.wheel_type='bicycle' OR review.vehicle_id IS NOT NULL)
 AND NOT EXISTS(SELECT 1 FROM driver_vehicle_records v WHERE v.id=review.vehicle_id AND (v.driver_id<>owner OR v.updated_at>review.reviewed_at))
 AND NOT EXISTS(
  SELECT 1 FROM unnest(policy.required_documents) kind WHERE
  CASE WHEN kind='vehicle_inspection' THEN NOT EXISTS(
    SELECT 1 FROM driver_inspections_records i JOIN driver_vehicle_records v ON v.id=i.vehicle_id
    WHERE v.id=review.vehicle_id AND i.status='completed' AND i.vehicle_revision=v.inspection_revision
      AND review.reviewed_at>=i.updated_at
    AND i.id=(SELECT newest.id FROM driver_inspections_records newest WHERE newest.vehicle_id=v.id ORDER BY newest.created_at DESC,newest.id DESC LIMIT 1))
  ELSE NOT COALESCE((
   SELECT d.status='approved' AND (d.expires_at IS NULL OR d.expires_at>NOW()) AND review.reviewed_at>=d.updated_at
   FROM driver_documents_records d WHERE d.driver_id=owner AND d.type=kind
    AND (CASE WHEN kind IN('vehicle_license','roadworthiness','auto_insurance','hackney_permit')
      THEN d.vehicle_id=review.vehicle_id ELSE d.vehicle_id IS NULL END)
   ORDER BY d.submitted_at DESC,d.id DESC LIMIT 1),FALSE)
  END
 ))
$$;

-- Minimal dispatch requirements attached to the existing trip/reservation ID.
-- Booking/lifecycle APIs will own creation; no client may label a ride delivery
-- merely by changing its ride category or WebSocket payload.
CREATE TABLE logistics_trip_requirements (
 trip_id UUID PRIMARY KEY REFERENCES trips(id) ON DELETE CASCADE,
 size TEXT NOT NULL CHECK(size IN('envelope','small','medium','large')),
 weight_grams INTEGER NOT NULL CHECK(weight_grams BETWEEN 1 AND 100000),
 package_slots INTEGER NOT NULL DEFAULT 1 CHECK(package_slots BETWEEN 1 AND 20)
);
CREATE FUNCTION logistics_trip_candidate(owner UUID, trip UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM logistics_trip_requirements job JOIN trips t ON t.id=job.trip_id
 JOIN logistics_partner_profiles p ON p.driver_id=owner
 WHERE job.trip_id=trip AND logistics_partner_ready(owner,t.market_code)
 AND job.size=ANY(p.sizes) AND job.weight_grams<=p.max_weight_grams AND job.package_slots<=p.package_slots)
$$;
