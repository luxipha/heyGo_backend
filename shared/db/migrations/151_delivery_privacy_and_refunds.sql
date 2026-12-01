ALTER TABLE delivery_refunds ADD COLUMN requested_by UUID REFERENCES admin_users(id);
CREATE OR REPLACE FUNCTION logistics_trip_candidate(owner UUID,trip UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT logistics_capacity_candidate(owner,trip) AND EXISTS(SELECT 1 FROM trips WHERE id=trip AND rider_id<>owner) AND NOT EXISTS(
 SELECT 1 FROM delivery_jobs j JOIN delivery_quotes q ON q.id=j.quote_id JOIN delivery_rate_policies p ON p.version=q.policy_version
 WHERE j.trip_id=trip AND (j.stage NOT IN('searching','scheduled') OR (p.service='scheduled' AND j.claimed_driver_id IS DISTINCT FROM owner)))
$$;
