package driverstate

import "fmt"

const MatchingRadiusMeters = 15000

// AvailabilityPredicate is shared by dispatch and Rider availability. Callers
// join driver_eligibility e and driver_live_locations l using driver alias d.
// Market/package/point/radius are trusted SQL expressions, never user text.
func AvailabilityPredicate(market, packageSlug, point, radius string) string {
	return AvailabilityPredicateForTrip(market, packageSlug, point, radius, "NULL")
}
func AvailabilityPredicateForTrip(market, packageSlug, point, radius, trip string) string {
	return fmt.Sprintf(`((NOT EXISTS(SELECT 1 FROM logistics_trip_requirements delivery WHERE delivery.trip_id=%s) AND driver_category_eligible(d.id,%s) AND driver_passenger_eligible(d.id)) OR logistics_trip_candidate(d.id,%s)) AND (d.status='available' AND d.available=TRUE OR %s IS NOT NULL AND d.status='on_trip' AND EXISTS(SELECT 1 FROM driver_assignments busy JOIN trips busy_trip ON busy_trip.id=busy.trip_id WHERE busy.driver_id=d.id AND busy.status='accepted' AND busy_trip.status IN('accepted','arrived','started'))) AND driver_stack_allows(d.id,%s)
 AND d.online_requested=TRUE AND d.location IS NOT NULL
 AND EXISTS(SELECT 1 FROM driver_socket_sessions s WHERE s.driver_id=d.id AND s.expires_at>NOW())
 AND d.online_market_code=%s AND driver_market_at(d.location)=%s
 AND l.recorded_at>=NOW()-INTERVAL '30 minutes'
 AND driver_balance_eligible(d.id,d.online_market_code) AND driver_commission_coverable(d.id,%s)
 AND ST_DWithin(d.location,%s,%s) AND driver_schedule_allows(d.id,%s)`, trip, packageSlug, trip, trip, trip, market, market, trip, point, radius, trip)
}
