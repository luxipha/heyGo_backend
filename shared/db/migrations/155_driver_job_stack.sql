-- One pending decision at a time; accepted jobs remain independently active.
DROP INDEX driver_one_active_offer_idx;
CREATE UNIQUE INDEX driver_one_pending_offer_idx ON driver_assignments(driver_id) WHERE status='offered';
CREATE INDEX driver_active_jobs_idx ON driver_assignments(driver_id,trip_id) WHERE status='accepted';

CREATE FUNCTION driver_stack_allows(owner UUID, candidate UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT NOT EXISTS(SELECT 1 FROM driver_assignments a WHERE a.driver_id=owner AND a.status='offered' AND a.trip_id<>candidate)
 AND (
   EXISTS(SELECT 1 FROM logistics_trip_requirements WHERE trip_id=candidate)
   OR NOT EXISTS(SELECT 1 FROM driver_assignments a JOIN trips t ON t.id=a.trip_id
     WHERE a.driver_id=owner AND a.trip_id<>candidate AND a.status='accepted' AND t.status IN('accepted','arrived','started')
     AND NOT EXISTS(SELECT 1 FROM logistics_trip_requirements l WHERE l.trip_id=t.id))
 )
 AND (
   NOT EXISTS(SELECT 1 FROM driver_assignments a JOIN trips t ON t.id=a.trip_id
     WHERE a.driver_id=owner AND a.trip_id<>candidate AND a.status='accepted' AND t.status IN('accepted','arrived','started')
     AND EXISTS(SELECT 1 FROM logistics_trip_requirements WHERE trip_id=candidate)
         <> EXISTS(SELECT 1 FROM logistics_trip_requirements l WHERE l.trip_id=t.id))
   OR EXISTS(SELECT 1 FROM logistics_partner_profiles p WHERE p.driver_id=owner AND p.wheel_type='car' AND p.purpose='rides_and_packages' AND p.with_passengers)
 )
$$;

-- Release only this job; other accepted jobs and pending offers retain custody.
CREATE FUNCTION driver_release_job(owner UUID, finished UUID) RETURNS VOID LANGUAGE SQL VOLATILE AS $$
 UPDATE drivers d SET
 status=CASE
 WHEN EXISTS(SELECT 1 FROM driver_assignments a WHERE a.driver_id=d.id AND a.trip_id<>finished AND a.status='accepted') THEN 'on_trip'
 WHEN EXISTS(SELECT 1 FROM driver_assignments a WHERE a.driver_id=d.id AND a.trip_id<>finished AND a.status='offered') THEN 'offered'
 WHEN d.online_requested AND driver_balance_eligible(d.id,d.online_market_code) AND driver_online_eligible(d.id,d.online_market_code) THEN 'available' ELSE 'offline' END,
 available=NOT EXISTS(SELECT 1 FROM driver_assignments a WHERE a.driver_id=d.id AND a.trip_id<>finished AND a.status IN('offered','accepted'))
 AND d.online_requested AND driver_balance_eligible(d.id,d.online_market_code) AND driver_online_eligible(d.id,d.online_market_code),
 updated_at=now() WHERE d.id=owner
$$;

-- Partners choose their job stack. Future passenger reservations retain their
-- existing passenger-only conflict guard; delivery claims do not block it.
CREATE OR REPLACE FUNCTION driver_schedule_allows(owner UUID,active_trip UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM logistics_trip_requirements WHERE trip_id=active_trip)
 OR driver_passenger_schedule_allows(owner,active_trip)
$$;
