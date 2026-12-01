-- Package-only partners must not claim passenger bookings through the
-- existing scheduled-ride route. Preserve every other scheduled predicate.
CREATE OR REPLACE FUNCTION scheduled_offer_eligible(owner UUID,booking UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM scheduled_rides s JOIN users rider ON rider.id=s.rider_id JOIN ride_fares f ON f.id=s.fare_id JOIN drivers d ON d.id=owner JOIN users u ON u.id=d.id JOIN driver_eligibility e ON e.driver_id=d.id
 WHERE s.id=booking AND s.rider_id<>owner AND driver_passenger_eligible(owner) AND u.active AND 'driver'=ANY(u.roles) AND rider.active AND NOT rider.rider_trip_restricted AND 'rider'=ANY(rider.roles)
 AND driver_category_eligible(owner,f.package_slug) AND driver_balance_eligible(owner,s.market_code)
 AND d.online_market_code=s.market_code
 AND NOT EXISTS(SELECT 1 FROM simulation_participants WHERE actor_user_id IN(owner,s.rider_id))
 AND NOT EXISTS(SELECT 1 FROM driver_ride_preferences p WHERE p.driver_id=owner AND ((cardinality(p.ride_types)>0 AND NOT f.package_slug=ANY(p.ride_types)) OR (cardinality(p.working_areas)>0 AND NOT s.origin_region_code=ANY(p.working_areas))
 OR (NOT p.long_distance AND COALESCE((f.route->'routes'->0->>'distance')::numeric,1e20)>25000)
 OR (NOT p.airport AND EXISTS(SELECT 1 FROM trip_geofences g WHERE g.kind='airport' AND g.status='approved' AND g.effective_from<=NOW() AND (g.effective_until IS NULL OR g.effective_until>NOW()) AND (ST_Covers(g.boundary,f.pickup::geometry) OR ST_Covers(g.boundary,f.destination::geometry))))))
 AND NOT EXISTS(SELECT 1 FROM driver_home_destinations h WHERE h.driver_id=owner AND h.enabled AND (d.location IS NULL OR NOT ST_Distance(f.destination,h.location)<ST_Distance(d.location,h.location))))
$$;
