-- Keep the passenger approval view unchanged. A declared packages-only purpose
-- restricts passenger offers even when an older passenger approval still exists.
CREATE FUNCTION driver_passenger_eligible(owner UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT COALESCE((SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=owner),FALSE)
 AND NOT EXISTS(SELECT 1 FROM logistics_partner_profiles p WHERE p.driver_id=owner AND (p.wheel_type<>'car' OR p.purpose='packages'))
$$;

CREATE FUNCTION driver_online_eligible(owner UUID, market TEXT) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT market IS NOT NULL AND (
  (driver_passenger_eligible(owner) AND EXISTS(SELECT 1 FROM ride_categories c WHERE driver_category_eligible(owner,c.slug)))
  OR logistics_partner_ready(owner,market))
$$;

-- Single authoritative package selection for the registration RPC. A delivery-
-- only partner has no passenger category; the empty slug is intentional and
-- cannot grant a passenger fare/category. Identity and vehicle values still
-- come exclusively from stored records.
CREATE FUNCTION driver_online_package(owner UUID) RETURNS TEXT LANGUAGE SQL STABLE AS $$
 SELECT COALESCE((SELECT c.slug FROM ride_categories c WHERE driver_passenger_eligible(owner) AND driver_category_eligible(owner,c.slug) ORDER BY c.slug LIMIT 1),'')
$$;

CREATE OR REPLACE FUNCTION refresh_driver_operating_market(target_driver UUID) RETURNS VOID AS $$
 UPDATE drivers d SET location=l.location,online_market_code=driver_market_at(l.location),
 status=CASE WHEN d.status IN('on_trip','offered') THEN d.status
  WHEN d.online_requested AND l.recorded_at>=NOW()-INTERVAL '30 minutes'
   AND driver_balance_eligible(d.id,driver_market_at(l.location))
   AND driver_online_eligible(d.id,driver_market_at(l.location)) THEN 'available' ELSE 'offline' END,
 available=CASE WHEN d.status IN('on_trip','offered') THEN FALSE
  ELSE d.online_requested AND l.recorded_at>=NOW()-INTERVAL '30 minutes'
   AND driver_balance_eligible(d.id,driver_market_at(l.location))
   AND driver_online_eligible(d.id,driver_market_at(l.location)) END,
 last_seen_at=NOW(),updated_at=NOW()
 FROM driver_live_locations l WHERE d.id=target_driver AND l.driver_id=d.id;
$$ LANGUAGE sql VOLATILE;
