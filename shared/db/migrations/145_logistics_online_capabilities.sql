-- Approval capability is location-independent so a newly approved partner can
-- open the socket and send their first GPS fix. Actual online registration and
-- matching still enforce the GPS-derived market, fresh location and balance.
CREATE FUNCTION driver_delivery_approved(owner UUID) RETURNS BOOLEAN LANGUAGE SQL STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM logistics_requirement_policies q
 WHERE q.enabled AND logistics_partner_ready(owner,q.market_code)
 AND EXISTS(SELECT 1 FROM trip_geofences g WHERE g.code=q.market_code AND g.kind='market' AND g.status='approved'
 AND g.effective_from<=NOW() AND (g.effective_until IS NULL OR g.effective_until>NOW())))
$$;
