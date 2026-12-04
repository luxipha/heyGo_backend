package tripstate

// Only an unfinished ride blocks a new ride. Package deliveries have their own
// recovery and run alongside rides. Completed trips and their unresolved
// settlements remain available in Rider Activity and Driver payments.
const RiderRecoverableSQL = `(t.status IN ('pending','assigned','accepted','arrived','started') AND NOT EXISTS(SELECT 1 FROM delivery_jobs dj WHERE dj.trip_id=t.id) AND NOT EXISTS(SELECT 1 FROM ride_fares lf WHERE lf.id=t.ride_fare_id AND lf.package_slug='logistics'))`
