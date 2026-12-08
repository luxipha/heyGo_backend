package driverstate

// AcceptGraceSQL is how long an accept the driver tapped in time is honoured
// while its queued command reaches trip-service. The gateway records the tap
// in driver_assignments.accept_requested_at only while the offer is live; the
// expiry worker holds such an offer for this long, then releases it in case
// the command was lost.
const AcceptGraceSQL = "INTERVAL '60 seconds'"

// RecordAcceptSQL records the driver's tap on a live offer. It takes the trip
// and driver IDs and changes nothing once the offer has expired.
const RecordAcceptSQL = `UPDATE driver_assignments SET accept_requested_at=NOW() WHERE trip_id=$1::UUID AND driver_id=$2::UUID AND status='offered' AND expires_at>NOW() AND accept_requested_at IS NULL`

// AcceptInTimeSQL is true when assignment a is still live, or its driver
// tapped Accept inside the offer window within the grace period.
const AcceptInTimeSQL = `(a.expires_at>NOW() OR (a.accept_requested_at IS NOT NULL AND a.accept_requested_at>NOW()-` + AcceptGraceSQL + `))`
