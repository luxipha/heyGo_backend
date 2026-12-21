package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
	"github.com/luxipha/heyGo_backend/shared/messaging"
	"github.com/luxipha/heyGo_backend/shared/observe/correlation"
	pb "github.com/luxipha/heyGo_backend/shared/proto/driver"
)

var ErrNoAvailableDriver = errors.New("no available driver")
var ErrTripAlreadyMatched = errors.New("trip is already matched")
var ErrNoActiveOffer = errors.New("trip has no active driver offer")

// ErrAssignmentNotActive means the Driver has no offered assignment for the
// trip: it expired, was accepted or declined already, or was reassigned.
// It is a permanent condition, not a failure to retry.
var ErrAssignmentNotActive = errors.New("active assignment not found")

// trustDistanceAdvantageMeters is the maximum proximity advantage granted to
// a higher-trust provider while dispatch has no driver-to-pickup ETA matrix.
// A missing snapshot defaults to the neutral baseline of 100.
const trustDistanceAdvantageMeters = 500

type Candidate struct {
	Driver    *pb.Driver
	Distance  float64
	Attempt   int
	ExpiresAt time.Time
	// ScheduledDirect marks a scheduled ride's dispatch to the driver who
	// claimed and checked in. They already committed, so the offer is accepted
	// for them instead of waiting on a 20-second tap.
	ScheduledDirect bool
}

// scheduledDirectSQL finds a dispatched scheduled ride offered to the driver
// who claimed it and checked in.
const scheduledDirectSQL = `SELECT EXISTS(SELECT 1 FROM trips t JOIN scheduled_rides s ON s.trip_id=t.id
	WHERE t.id=$1::uuid AND t.preferred_driver_id=$2::uuid AND s.driver_id=$2::uuid AND s.ready_at IS NOT NULL)`

type RetryTrip struct {
	TripID           string
	Payload          []byte
	PreviousDriverID string
}

type DriverRepo interface {
	UpsertOnline(context.Context, *pb.Driver) (*pb.Driver, error)
	SetOffline(context.Context, string) error
	UpdateLocation(context.Context, string, float64, float64) (string, error)
	MatchAndReserve(context.Context, string, string, float64, float64, float64, time.Duration, []byte) (*Candidate, error)
	ActiveOffer(context.Context, string) (*Candidate, error)
	DeclineAssignment(context.Context, string, string) (*RetryTrip, error)
	ExpireOffers(context.Context, int) ([]RetryTrip, error)
}

func (r *postgresDriverRepo) ActiveOffer(ctx context.Context, tripID string) (*Candidate, error) {
	candidate := &Candidate{Driver: &pb.Driver{}}
	err := r.pool.QueryRow(ctx, `SELECT a.driver_id::TEXT,a.attempt,a.expires_at,d.name,d.profile_pic,d.car_plate,d.package_slug FROM driver_assignments a
		JOIN drivers d ON d.id=a.driver_id
		WHERE a.trip_id=$1::UUID AND a.status='offered' ORDER BY a.attempt DESC LIMIT 1`, tripID).
		Scan(&candidate.Driver.Id, &candidate.Attempt, &candidate.ExpiresAt, &candidate.Driver.Name, &candidate.Driver.ProfilePic, &candidate.Driver.CarPlate, &candidate.Driver.PackageSlug)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoActiveOffer
	}
	if err != nil {
		return nil, fmt.Errorf("read active driver offer: %w", err)
	}
	if err := r.pool.QueryRow(ctx, scheduledDirectSQL, tripID, candidate.Driver.Id).Scan(&candidate.ScheduledDirect); err != nil {
		return nil, fmt.Errorf("read scheduled direct offer: %w", err)
	}
	return candidate, nil
}

type postgresDriverRepo struct{ pool *pgxpool.Pool }

func NewPostgresDriverRepository(pool *pgxpool.Pool) DriverRepo {
	return &postgresDriverRepo{pool: pool}
}

func (r *postgresDriverRepo) UpsertOnline(ctx context.Context, d *pb.Driver) (*pb.Driver, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('referral-settings'))`); err != nil {
		return nil, err
	}
	result, err := tx.Exec(ctx, `INSERT INTO drivers(id,name,profile_pic,car_plate,package_slug,status,available,online_requested,location,online_market_code,last_seen_at)
	SELECT p.driver_id,p.display_name,p.photo_url,COALESCE(v.plate,''),driver_online_package(p.driver_id),'available',TRUE,TRUE,l.location,driver_market_at(l.location),NOW()
	FROM driver_profiles p LEFT JOIN driver_vehicles v ON v.driver_id=p.driver_id
	JOIN driver_eligibility e ON e.driver_id=p.driver_id
	JOIN driver_live_locations l ON l.driver_id=p.driver_id
	WHERE p.driver_id=$1::UUID AND driver_online_package(p.driver_id)=$2 AND driver_online_eligible(p.driver_id,driver_market_at(l.location))
	AND l.recorded_at>=NOW()-INTERVAL '30 minutes'
	AND EXISTS(SELECT 1 FROM driver_socket_sessions socket WHERE socket.driver_id=p.driver_id AND socket.expires_at>NOW())
	AND driver_balance_eligible(p.driver_id,driver_market_at(l.location))
	ON CONFLICT(id) DO UPDATE SET name=EXCLUDED.name,profile_pic=EXCLUDED.profile_pic,car_plate=EXCLUDED.car_plate,package_slug=EXCLUDED.package_slug,
	status=CASE WHEN drivers.status IN ('on_trip','offered') THEN drivers.status ELSE 'available' END,
	available=CASE WHEN drivers.status IN ('on_trip','offered') THEN FALSE ELSE TRUE END,online_requested=TRUE,
	location=EXCLUDED.location,online_market_code=EXCLUDED.online_market_code,last_seen_at=NOW(),updated_at=NOW()`, d.Id, d.PackageSlug)
	if err != nil {
		return nil, fmt.Errorf("register driver: %w", err)
	}
	if result.RowsAffected() == 0 {
		return nil, fmt.Errorf("driver is not eligible to go online or package does not match")
	}
	if err = reconcileTerminalAssignments(ctx, tx, d.Id); err != nil {
		return nil, err
	}
	// Only a successful server-accepted online transition is activation evidence.
	if _, err = tx.Exec(ctx, `INSERT INTO driver_first_online(driver_id)
 SELECT u.id FROM users u WHERE u.id=$1::uuid AND u.active AND u.phone_verified_at IS NOT NULL AND COALESCE(u.phone_e164,'')<>''
 AND NOT EXISTS(SELECT 1 FROM simulation_participants sp WHERE sp.actor_user_id=u.id)
 ON CONFLICT DO NOTHING`, d.Id); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return r.get(ctx, d.Id)
}

// Repair reservations left behind by legacy terminal cleanup. Terminal trip
// states are authoritative; never release a pending or active trip here.
// Called after the driver row is locked by the accepted online transition.
func reconcileTerminalAssignments(ctx context.Context, tx pgx.Tx, driverID string) error {
	rows, err := tx.Query(ctx, `UPDATE driver_assignments a
 SET status=CASE WHEN t.status='completed' THEN 'completed' ELSE 'cancelled' END,
 responded_at=COALESCE(a.responded_at,NOW())
 FROM trips t WHERE t.id=a.trip_id AND a.driver_id=$1::uuid
 AND a.status IN('offered','accepted') AND t.status IN('completed','cancelled')
 RETURNING a.trip_id::text`, driverID)
	if err != nil {
		return err
	}
	var finished string
	for rows.Next() {
		if err = rows.Scan(&finished); err != nil {
			break
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil || finished == "" {
		return err
	}
	// Recompute from the remaining stack, preserving other accepted jobs and
	// pending offers as well as the normal balance/eligibility gates.
	_, err = tx.Exec(ctx, `SELECT driver_release_job($1::uuid,$2::uuid)`, driverID, finished)
	return err
}

func (r *postgresDriverRepo) SetOffline(ctx context.Context, id string) error {
	_, err := r.pool.Exec(ctx, `UPDATE drivers SET status=CASE WHEN status='on_trip' THEN status ELSE 'offline' END,available=FALSE,online_requested=FALSE,last_seen_at=NOW(),updated_at=NOW() WHERE id=$1::UUID`, id)
	if err != nil {
		return fmt.Errorf("set driver offline: %w", err)
	}
	return nil
}

func (r *postgresDriverRepo) UpdateLocation(ctx context.Context, id string, lat, lng float64) (string, error) {
	if lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		return "", fmt.Errorf("invalid coordinates")
	}
	// The gateway persists the reading before publishing the command. Read
	// that row so a delayed Pub/Sub message cannot move a driver backwards.
	_, err := r.pool.Exec(ctx, `SELECT refresh_driver_operating_market($1::UUID)`, id)
	if err != nil {
		return "", fmt.Errorf("update online driver market: %w", err)
	}
	var riderID string
	err = r.pool.QueryRow(ctx, `SELECT rider_id::TEXT FROM trips WHERE assigned_driver_id=$1::UUID AND status IN ('accepted','arrived','started') ORDER BY updated_at DESC LIMIT 1`, id).Scan(&riderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find assigned rider: %w", err)
	}
	return riderID, nil
}

func (r *postgresDriverRepo) MatchAndReserve(ctx context.Context, tripID, packageSlug string, lat, lng, radius float64, ttl time.Duration, payload []byte) (*Candidate, error) {
	if !json.Valid(payload) {
		return nil, fmt.Errorf("invalid trip payload")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var tripStatus string
	var deadline time.Time
	if err := tx.QueryRow(ctx, `SELECT status,COALESCE(matching_deadline,created_at+INTERVAL '2 minutes') FROM trips WHERE id=$1::UUID FOR UPDATE`, tripID).Scan(&tripStatus, &deadline); err != nil {
		return nil, fmt.Errorf("lock trip for matching: %w", err)
	}
	if tripStatus != "pending" {
		return nil, ErrTripAlreadyMatched
	}
	var pickupNote string
	var scheduledID *string
	var scheduledAt *time.Time
	if err := tx.QueryRow(ctx, `SELECT t.pickup_note,s.id::text,s.pickup_at FROM trips t LEFT JOIN scheduled_rides s ON s.trip_id=t.id WHERE t.id=$1::uuid`, tripID).Scan(&pickupNote, &scheduledID, &scheduledAt); err != nil {
		return nil, err
	}
	var offerSource map[string]any
	if err := json.Unmarshal(payload, &offerSource); err != nil {
		return nil, err
	}
	if offerSource == nil {
		return nil, fmt.Errorf("invalid trip offer payload")
	}
	if trip, ok := offerSource["trip"].(map[string]any); ok {
		trip["pickupNote"] = pickupNote
		if scheduledID != nil {
			trip["scheduledBookingId"] = *scheduledID
			trip["scheduledPickupAt"] = scheduledAt
		}
	} else {
		offerSource["pickupNote"] = pickupNote
	}
	payload, err = json.Marshal(offerSource)
	if err != nil {
		return nil, err
	}
	if !deadline.After(time.Now()) {
		if err := finishMatching(ctx, tx, tripID, "timeout"); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return nil, ErrNoAvailableDriver
	}
	simulationMatchingSnapshot(ctx, tx, tripID, packageSlug, lat, lng, radius)
	c := &Candidate{Driver: &pb.Driver{Location: &pb.Location{}}}
	err = tx.QueryRow(ctx, `SELECT d.id::TEXT,d.name,d.profile_pic,d.car_plate,d.package_slug,ST_Y(d.location::geometry),ST_X(d.location::geometry),ST_Distance(d.location,ST_SetSRID(ST_MakePoint($3,$2),4326)::geography)
	FROM drivers d JOIN users u ON u.id=d.id JOIN driver_eligibility e ON e.driver_id=d.id
	JOIN driver_live_locations l ON l.driver_id=d.id JOIN trips t ON t.id=$5::UUID
	WHERE `+driverstate.AvailabilityPredicateForTrip("t.market_code", "$1", "ST_SetSRID(ST_MakePoint($3,$2),4326)::geography", "$4", "t.id")+` AND (EXISTS(SELECT 1 FROM logistics_trip_requirements delivery WHERE delivery.trip_id=t.id) OR driver_ride_preference_matches(d.id,t.id)) AND NOT EXISTS(SELECT 1 FROM driver_assignments a WHERE a.trip_id=$5::UUID AND a.driver_id=d.id)
	ORDER BY CASE WHEN d.id=t.preferred_driver_id THEN 0 ELSE 1 END,ST_Distance(d.location,ST_SetSRID(ST_MakePoint($3,$2),4326)::geography)-LEAST(GREATEST(COALESCE(u.provider_trust_score,100)-100,0)*2,$6),d.last_seen_at DESC FOR UPDATE OF d SKIP LOCKED LIMIT 1`, packageSlug, lat, lng, radius, tripID, trustDistanceAdvantageMeters).Scan(&c.Driver.Id, &c.Driver.Name, &c.Driver.ProfilePic, &c.Driver.CarPlate, &c.Driver.PackageSlug, &c.Driver.Location.Latitude, &c.Driver.Location.Longitude, &c.Distance)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := finishMatching(ctx, tx, tripID, "no_drivers"); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return nil, ErrNoAvailableDriver
	}

	if err != nil {
		return nil, fmt.Errorf("find nearby driver: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(attempt),0)+1 FROM driver_assignments WHERE trip_id=$1::UUID`, tripID).Scan(&c.Attempt); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, `INSERT INTO driver_assignments(trip_id,driver_id,attempt,status,expires_at,trip_payload) VALUES($1::UUID,$2::UUID,$3,'offered',LEAST(NOW()+make_interval(secs=>$4),(SELECT matching_deadline FROM trips WHERE id=$1::UUID)),COALESCE(jsonb_set($5::jsonb,'{trip,delivery}',delivery_metadata($1::uuid)),$5::jsonb)) RETURNING expires_at`, tripID, c.Driver.Id, c.Attempt, ttl.Seconds(), payload).Scan(&c.ExpiresAt); err != nil {
		return nil, fmt.Errorf("create driver offer: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE drivers SET status=CASE WHEN EXISTS(SELECT 1 FROM driver_assignments a WHERE a.driver_id=drivers.id AND a.status='accepted') THEN 'on_trip' ELSE 'offered' END,available=FALSE,updated_at=NOW() WHERE id=$1::UUID`, c.Driver.Id); err != nil {
		return nil, err
	}
	result, err := tx.Exec(ctx, `UPDATE trips SET status='assigned',assigned_driver_id=$2::UUID,updated_at=NOW(),version=version+1 WHERE id=$1::UUID AND status IN('pending','assigned')`, tripID, c.Driver.Id)
	if err != nil {
		return nil, err
	}
	if result.RowsAffected() != 1 {
		return nil, fmt.Errorf("trip is no longer matchable")
	}
	var tripEvent messaging.TripEventData
	if err := json.Unmarshal(payload, &tripEvent); err != nil {
		return nil, fmt.Errorf("invalid trip offer source payload: %w", err)
	}
	if tripEvent.Trip == nil {
		return nil, fmt.Errorf("trip offer source payload has no trip")
	}
	tripEvent.Trip.Status = "assigned"
	tripJSON, err := json.Marshal(tripEvent.Trip)
	if err != nil {
		return nil, err
	}
	tripJSON, err = mergeNoShowDebtOfferFields(payload, tripJSON)
	if err != nil {
		return nil, err
	}
	var deliveryData []byte
	if err = tx.QueryRow(ctx, `SELECT delivery_metadata($1::uuid)`, tripID).Scan(&deliveryData); err != nil {
		return nil, err
	}
	if len(deliveryData) > 0 && string(deliveryData) != "null" {
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(tripJSON, &fields); err != nil {
			return nil, err
		}
		fields["delivery"] = deliveryData
		// Preserve route metrics, withhold exact navigation geometry until accepted.
		var routeFields map[string]json.RawMessage
		if len(fields["route"]) > 0 {
			if err = json.Unmarshal(fields["route"], &routeFields); err != nil {
				return nil, err
			}
			delete(routeFields, "geometry")
			fields["route"], err = json.Marshal(routeFields)
			if err != nil {
				return nil, err
			}
		}
		// Area only before acceptance: the rider can judge the job, while the
		// sender's and recipient's exact addresses stay private until accepted.
		// The trip event carries no places, so read them from the trip's fare.
		var pickupPlace, destinationPlace []byte
		if err = tx.QueryRow(ctx, `SELECT f.pickup_metadata,f.destination_metadata FROM trips t JOIN ride_fares f ON f.id=t.ride_fare_id WHERE t.id=$1::uuid`, tripID).Scan(&pickupPlace, &destinationPlace); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		for key, place := range map[string][]byte{"pickupMetadata": pickupPlace, "destinationMetadata": destinationPlace} {
			if area := driverstate.DeliveryOfferArea(place); area != nil {
				fields[key] = area
			} else {
				delete(fields, key)
			}
		}
		delete(fields, "pickupNote")
		tripJSON, err = json.Marshal(fields)
		if err != nil {
			return nil, err
		}
	}
	offer, err := json.Marshal(map[string]any{"trip": json.RawMessage(tripJSON), "offer": map[string]any{"attempt": c.Attempt, "expiresAt": c.ExpiresAt}})
	if err != nil {
		return nil, err
	}
	if err := enqueueDriverOffer(ctx, tx, tripID, c.Driver.Id, offer); err != nil {
		return nil, fmt.Errorf("enqueue driver offer: %w", err)
	}
	if err := tx.QueryRow(ctx, scheduledDirectSQL, tripID, c.Driver.Id).Scan(&c.ScheduledDirect); err != nil {
		return nil, fmt.Errorf("read scheduled direct offer: %w", err)
	}
	if c.ScheduledDirect {
		// Same record the gateway makes on a tap, so the accept stays valid
		// even if the queue delivers it after the offer window.
		if _, err := tx.Exec(ctx, driverstate.RecordAcceptSQL, tripID, c.Driver.Id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// Commit the offer and its socket event together. A short-lived offer must not
// spend its response window waiting for broker delivery to the gateway. Keep
// the outbox event ID so eventual Pub/Sub replay cannot duplicate the event or
// its notification.
func enqueueDriverOffer(ctx context.Context, tx pgx.Tx, tripID, driverID string, offer []byte) error {
	var outboxID int64
	var stored json.RawMessage
	if err := tx.QueryRow(ctx, `INSERT INTO trip_event_outbox(trip_id,topic,recipient_id,payload,correlation_id)
		VALUES($1::UUID,$2,$3::UUID,$4::JSONB,$5)
		ON CONFLICT(trip_id,topic,recipient_id,attempt) DO UPDATE SET payload=trip_event_outbox.payload
		RETURNING id,payload`, tripID, contracts.DriverCmdTripRequest, driverID, offer, correlation.FromContext(ctx)).Scan(&outboxID, &stored); err != nil {
		return err
	}
	_, err := messaging.AppendEventTx(ctx, tx, driverID, fmt.Sprintf("trip-outbox-%d", outboxID), contracts.DriverCmdTripRequest, stored)
	return err
}

func mergeNoShowDebtOfferFields(source, tripJSON []byte) ([]byte, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(source, &envelope); err != nil {
		return nil, err
	}
	rawTrip, ok := envelope["trip"]
	if !ok {
		return tripJSON, nil
	}
	var sourceTrip map[string]json.RawMessage
	if err := json.Unmarshal(rawTrip, &sourceTrip); err != nil {
		return nil, err
	}
	debt, hasDebt := sourceTrip["noShowDebtKobo"]
	due, hasDue := sourceTrip["amountDueKobo"]
	if !hasDebt && !hasDue && sourceTrip["pickupNote"] == nil && sourceTrip["scheduledBookingId"] == nil {
		return tripJSON, nil
	}
	var destination map[string]json.RawMessage
	if err := json.Unmarshal(tripJSON, &destination); err != nil {
		return nil, err
	}
	var selected map[string]json.RawMessage
	if err := json.Unmarshal(destination["selectedFare"], &selected); err != nil {
		return nil, err
	}
	if hasDebt {
		selected["noShowDebtKobo"] = debt
		destination["noShowDebtKobo"] = debt
	}
	if hasDue {
		selected["amountDueKobo"] = due
		destination["amountDueKobo"] = due
	}
	if note, ok := sourceTrip["pickupNote"]; ok {
		destination["pickupNote"] = note
	}
	for _, key := range []string{"scheduledBookingId", "scheduledPickupAt"} {
		if v, ok := sourceTrip[key]; ok {
			destination[key] = v
		}
	}
	selectedJSON, err := json.Marshal(selected)
	if err != nil {
		return nil, err
	}
	destination["selectedFare"] = selectedJSON
	return json.Marshal(destination)
}

func (r *postgresDriverRepo) DeclineAssignment(ctx context.Context, tripID, driverID string) (*RetryTrip, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var payload []byte
	err = tx.QueryRow(ctx, `UPDATE driver_assignments SET status='declined',responded_at=NOW() WHERE trip_id=$1::UUID AND driver_id=$2::UUID AND status='offered' RETURNING trip_payload`, tripID, driverID).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAssignmentNotActive
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT driver_release_job($1::uuid,$2::uuid)`, driverID, tripID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE trips SET status='pending',assigned_driver_id=NULL,updated_at=NOW(),version=version+1 WHERE id=$1::UUID AND status='assigned'`, tripID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &RetryTrip{TripID: tripID, Payload: payload, PreviousDriverID: driverID}, nil
}

func (r *postgresDriverRepo) ExpireOffers(ctx context.Context, limit int) ([]RetryTrip, error) {
	if err := r.expireMatchingDeadlines(ctx, limit); err != nil {
		return nil, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT trip_id::TEXT,driver_id::TEXT,trip_payload FROM driver_assignments WHERE status='offered' AND ((accept_requested_at IS NULL AND expires_at<=NOW()) OR accept_requested_at<=NOW()-`+driverstate.AcceptGraceSQL+`) ORDER BY expires_at FOR UPDATE SKIP LOCKED LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type expired struct {
		tripID, driverID string
		payload          []byte
	}
	var items []expired
	for rows.Next() {
		var item expired
		if err := rows.Scan(&item.tripID, &item.driverID, &item.payload); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	result := make([]RetryTrip, 0, len(items))
	for _, item := range items {
		if _, err := tx.Exec(ctx, `UPDATE driver_assignments SET status='timed_out',responded_at=NOW() WHERE trip_id=$1::UUID AND driver_id=$2::UUID AND status='offered'`, item.tripID, item.driverID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `SELECT driver_release_job($1::uuid,$2::uuid)`, item.driverID, item.tripID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE trips SET status='pending',assigned_driver_id=NULL,updated_at=NOW(),version=version+1 WHERE id=$1::UUID AND status='assigned'`, item.tripID); err != nil {
			return nil, err
		}
		result = append(result, RetryTrip{TripID: item.tripID, Payload: item.payload, PreviousDriverID: item.driverID})
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

func (r *postgresDriverRepo) get(ctx context.Context, id string) (*pb.Driver, error) {
	d := &pb.Driver{Location: &pb.Location{}}
	err := r.pool.QueryRow(ctx, `SELECT id::TEXT,name,profile_pic,car_plate,package_slug,COALESCE(ST_Y(location::geometry),0),COALESCE(ST_X(location::geometry),0) FROM drivers WHERE id=$1::UUID`, id).Scan(&d.Id, &d.Name, &d.ProfilePic, &d.CarPlate, &d.PackageSlug, &d.Location.Latitude, &d.Location.Longitude)
	if err != nil {
		return nil, fmt.Errorf("get driver: %w", err)
	}
	return d, nil
}

func finishMatching(ctx context.Context, tx pgx.Tx, tripID, outcome string) error {
	var rider string
	if err := tx.QueryRow(ctx, `UPDATE trips SET status='cancelled',matching_outcome=$2,cancellation_reason='matching_'||$2,cancelled_at=NOW(),updated_at=NOW(),version=version+1 WHERE id=$1::UUID AND status IN ('pending','assigned') RETURNING rider_id::TEXT`, tripID, outcome).Scan(&rider); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE driver_assignments SET status='timed_out',responded_at=NOW() WHERE trip_id=$1::UUID AND status='offered'`, tripID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT driver_release_job((SELECT assigned_driver_id FROM trips WHERE id=$1::uuid),$1::uuid)`, tripID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT refresh_driver_operating_market(assigned_driver_id) FROM trips WHERE id=$1::UUID AND assigned_driver_id IS NOT NULL`, tripID); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]any{"trip": map[string]any{"id": tripID, "riderID": rider, "status": "cancelled"}, "matchingOutcome": outcome})
	_, err := tx.Exec(ctx, `INSERT INTO trip_event_outbox(trip_id,topic,recipient_id,payload) VALUES($1::UUID,$2,$3::UUID,$4::JSONB) ON CONFLICT DO NOTHING`, tripID, contracts.TripEventNoDriversFound, rider, payload)
	return err
}
func (r *postgresDriverRepo) expireMatchingDeadlines(ctx context.Context, limit int) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `SELECT t.id::TEXT FROM trips t WHERE t.status IN ('pending','assigned') AND t.matching_deadline<=NOW()
		AND NOT EXISTS(SELECT 1 FROM driver_assignments a WHERE a.trip_id=t.id AND a.status='offered' AND a.accept_requested_at<t.matching_deadline AND a.accept_requested_at>NOW()-`+driverstate.AcceptGraceSQL+`)
		ORDER BY t.matching_deadline FOR UPDATE OF t SKIP LOCKED LIMIT $1`, limit)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := finishMatching(ctx, tx, id, "timeout"); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
