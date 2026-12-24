package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/messaging"
)

// riderTrips exposes trip details and availability, never the passenger manifest.
func (a *interstateAPI) riderTrips(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	policy, err := readInterstatePolicy(c.Request.Context(), a.pool)
	if err != nil {
		interstateFail(c, err)
		return
	}
	if !policy.Enabled {
		heroData(c, gin.H{"trips": []gin.H{}})
		return
	}
	rows, err := a.pool.Query(c.Request.Context(), `SELECT t.id::text,t.driver_id::text FROM interstate_trips t
 WHERE t.status='open' AND t.depart_at>$1 AND EXISTS(SELECT 1 FROM driver_eligibility e WHERE e.driver_id=t.driver_id AND e.eligible_to_drive)
 ORDER BY t.depart_at LIMIT 100`, a.clock())
	if err != nil {
		interstateFail(c, err)
		return
	}
	type pair struct{ id, driver string }
	var ids []pair
	for rows.Next() {
		var p pair
		if err = rows.Scan(&p.id, &p.driver); err != nil {
			rows.Close()
			interstateFail(c, err)
			return
		}
		ids = append(ids, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		interstateFail(c, err)
		return
	}
	trips := []gin.H{}
	for _, p := range ids {
		post, e := a.riderPost(c.Request.Context(), p.id, p.driver)
		if e != nil {
			interstateFail(c, e)
			return
		}
		trips = append(trips, post)
	}
	heroData(c, gin.H{"trips": trips})
}

func interstateDriverEvent(ctx context.Context, tx pgx.Tx, driver, trip string, revision int64, kind string, booking ...gin.H) error {
	payload := gin.H{"audience": "driver", "tripId": trip, "refreshInterstate": true}
	if len(booking) > 0 {
		for key, value := range booking[0] {
			payload[key] = value
		}
	}
	if kind == "reconfirmed" {
		payload["title"] = "Rider is still coming"
		payload["message"] = "A booked rider confirmed they are still coming on your interstate trip."
	}
	if kind == "requested" {
		payload["title"] = "New seat request"
		payload["message"] = "A rider requested seats on your interstate trip. Review their request."
	}
	if kind == "withdrawn" {
		payload["title"] = "Interstate booking cancelled"
		payload["message"] = "A rider cancelled their seat request or booking. Open your trip to check the available seats."
	}
	if kind == "expired" {
		payload["title"] = "Interstate request expired"
		payload["message"] = "A seat request expired. Open your trip to review the remaining requests and bookings."
	}
	data, _ := json.Marshal(payload)
	_, err := messaging.AppendEventTx(ctx, tx, driver, fmt.Sprintf("interstate:%s:%d:%s", trip, revision, kind), "interstate.event."+kind, data)
	return err
}

func (a *interstateAPI) requestSeats(c *gin.Context) {
	var b struct {
		Seats int    `json:"seats"`
		Note  string `json:"note"`
	}
	if c.ShouldBindJSON(&b) != nil || b.Seats < 1 || b.Seats > interstateMaxSeats || len([]rune(b.Note)) > 200 {
		driverError(c, 400, "invalid_interstate_request", "Choose your seats and keep the note under 200 characters.")
		return
	}
	trip := c.Param("tripID")
	if uuid.Validate(trip) != nil {
		driverError(c, 404, "interstate_trip_not_found", "This trip was not found.")
		return
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		interstateFail(c, err)
		return
	}
	defer tx.Rollback(ctx)
	policy, err := readInterstatePolicy(ctx, tx)
	if err != nil {
		interstateFail(c, err)
		return
	}
	if !policy.Enabled {
		driverError(c, 403, "interstate_closed", "Interstate trips are not open yet.")
		return
	}
	var driver, status string
	var open bool
	var at time.Time
	var seats int
	var revision int64
	err = tx.QueryRow(ctx, `SELECT driver_id::text,status,requests_open,depart_at,seats,revision FROM interstate_trips WHERE id=$1::uuid FOR UPDATE`, trip).Scan(&driver, &status, &open, &at, &seats, &revision)
	if err != nil {
		interstateFail(c, err)
		return
	}
	owner := riderAccountOwner(c)
	if driver == owner || status != "open" || !open || !at.After(a.clock()) {
		driverError(c, 409, "interstate_requests_closed", "This trip is not taking requests.")
		return
	}
	var eligible bool
	if err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=$1::uuid),false)`, driver).Scan(&eligible); err != nil {
		interstateFail(c, err)
		return
	}
	if !eligible {
		driverError(c, 409, "interstate_requests_closed", "This trip is not taking requests.")
		return
	}
	var name, phone string
	err = tx.QueryRow(ctx, `SELECT p.display_name,u.phone_e164 FROM users u JOIN rider_profiles p ON p.rider_id=u.id WHERE u.id=$1::uuid AND u.active AND u.phone_verified_at IS NOT NULL`, owner).Scan(&name, &phone)
	if err != nil || strings.TrimSpace(name) == "" {
		driverError(c, 403, "interstate_contact_required", "Add your name and verify your phone before requesting seats.")
		return
	}
	if _, ok := normalizeInterstatePhone(phone); !ok {
		driverError(c, 403, "interstate_contact_required", "Verify a Nigerian mobile number before requesting seats.")
		return
	}
	// Retry the same request without inserting another or changing its seat count.
	var existing, existingStatus string
	err = tx.QueryRow(ctx, `SELECT id::text,status FROM interstate_bookings WHERE trip_id=$1::uuid AND rider_id=$2::uuid AND status IN ('requested','confirmed')`, trip, owner).Scan(&existing, &existingStatus)
	if err == nil {
		heroData(c, gin.H{"id": existing, "status": existingStatus})
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		interstateFail(c, err)
		return
	}
	var booked int
	err = tx.QueryRow(ctx, `SELECT COALESCE(SUM(seats),0) FROM interstate_bookings WHERE trip_id=$1::uuid AND status='confirmed'`, trip).Scan(&booked)
	if err != nil {
		interstateFail(c, err)
		return
	}
	if b.Seats > seats-booked {
		driverError(c, 409, "interstate_not_enough_seats", "There are not enough seats left.")
		return
	}
	id := uuid.NewString()
	expiry := a.clock().Add(time.Duration(policy.RequestAnswer) * time.Minute)
	if expiry.After(at) {
		expiry = at
	}
	_, err = tx.Exec(ctx, `INSERT INTO interstate_bookings(id,trip_id,rider_id,name,phone_e164,seats,note,source,status,expires_at)VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,'rider','requested',$8)`, id, trip, owner, name, phone, b.Seats, strings.TrimSpace(b.Note), expiry)
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE interstate_trips SET revision=revision+1,updated_at=NOW() WHERE id=$1::uuid`, trip)
	}
	if err == nil {
		err = interstateDriverEvent(ctx, tx, driver, trip, revision+1, "requested")
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"id": id, "status": "requested"}})
}

func (a *interstateAPI) answerRequest(accept bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		booking := c.Param("bookingID")
		if uuid.Validate(booking) != nil {
			driverError(c, 404, "interstate_request_not_found", "This request was not found.")
			return
		}
		var body struct {
			Revision int64 `json:"revision"`
		}
		if c.Request.ContentLength != 0 && c.ShouldBindJSON(&body) != nil {
			driverError(c, 400, "invalid_interstate_request", "This request could not be read.")
			return
		}
		a.mutate(c, interstateRevision(c, body.Revision), []string{"open"}, func(ctx context.Context, tx pgx.Tx, t *lockedInterstateTrip) error {
			var status string
			var seats int
			var expires *time.Time
			err := tx.QueryRow(ctx, `SELECT status,seats,expires_at FROM interstate_bookings WHERE id=$1::uuid AND trip_id=$2::uuid AND rider_id IS NOT NULL FOR UPDATE`, booking, t.ID).Scan(&status, &seats, &expires)
			if err != nil {
				return err
			}
			target := "declined"
			if accept {
				target = "confirmed"
			}
			if status == target {
				return nil
			}
			if status != "requested" {
				return &interstateProblem{409, "interstate_request_answered", "This request has already been answered."}
			}
			if expires != nil && !expires.After(a.clock()) {
				return &interstateProblem{409, "interstate_request_expired", "This request has expired. Refresh your trip."}
			}
			if !t.DepartAt.After(a.clock()) {
				return &interstateProblem{409, "interstate_departed", "This trip is no longer taking bookings."}
			}
			if accept {
				var eligible bool
				if err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=$1::uuid),false)`, t.Driver).Scan(&eligible); err != nil {
					return err
				}
				if !eligible {
					return &interstateProblem{403, "interstate_not_eligible", "This car is not eligible for interstate trips."}
				}
				var booked int
				if err = tx.QueryRow(ctx, `SELECT COALESCE(SUM(seats),0) FROM interstate_bookings WHERE trip_id=$1::uuid AND status='confirmed'`, t.ID).Scan(&booked); err != nil {
					return err
				}
				if seats > t.Seats-booked {
					return &interstateProblem{409, "interstate_not_enough_seats", "There are not enough seats left. Decline this request or wait for a seat to open."}
				}
			}
			if _, err = tx.Exec(ctx, `UPDATE interstate_bookings SET status=$3,accepted_at=CASE WHEN $3='confirmed' THEN NOW() ELSE accepted_at END,updated_at=NOW() WHERE id=$1::uuid AND trip_id=$2::uuid`, booking, t.ID, target); err != nil {
				return err
			}
			title, message := "Your request was declined", "The driver declined your interstate seat request. You can choose another trip."
			if accept {
				title = "Your interstate seat is booked"
				message = "The driver accepted your request. Your seats are confirmed. Pay cash on the day."
			}
			return notifyInterstateRiders(ctx, tx, t.ID, t.Revision+1, booking, target, title, message)
		})
	}
}

func (a *interstateAPI) withdrawRequest(c *gin.Context) {
	if uuid.Validate(c.Param("bookingID")) != nil {
		driverError(c, 404, "interstate_request_not_found", "This request was not found.")
		return
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		interstateFail(c, err)
		return
	}
	defer tx.Rollback(ctx)
	var trip, driver, status, riderName string
	var revision int64
	err = tx.QueryRow(ctx, `SELECT t.id::text,t.driver_id::text,t.revision,b.status,b.name FROM interstate_trips t JOIN interstate_bookings b ON b.trip_id=t.id WHERE b.id=$1::uuid AND b.rider_id=$2::uuid FOR UPDATE OF t`, c.Param("bookingID"), riderAccountOwner(c)).Scan(&trip, &driver, &revision, &status, &riderName)
	if err == nil && status != "requested" && status != "removed" {
		driverError(c, 409, "interstate_request_answered", "This request has already been answered.")
		return
	}
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE interstate_bookings SET status='removed',updated_at=NOW() WHERE id=$1::uuid AND rider_id=$2::uuid AND status='requested'`, c.Param("bookingID"), riderAccountOwner(c))
	}
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE interstate_trips SET revision=revision+1 WHERE id=$1::uuid`, trip)
	}
	if err == nil {
		err = interstateDriverEvent(ctx, tx, driver, trip, revision+1, "withdrawn", gin.H{"bookingId": c.Param("bookingID"), "previousStatus": status, "riderName": riderName})
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"status": "removed"})
}

// Lock the trip before changing its requests, just as accept/decline does.
func expireInterstateRequests(ctx context.Context, pool *pgxpool.Pool, now time.Time) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var trip, driver string
	var revision int64
	err = tx.QueryRow(ctx, `SELECT t.id::text,t.driver_id::text,t.revision FROM interstate_trips t WHERE EXISTS(SELECT 1 FROM interstate_bookings b WHERE b.trip_id=t.id AND b.status='requested' AND b.expires_at<=$1) ORDER BY t.id LIMIT 1 FOR UPDATE SKIP LOCKED`, now).Scan(&trip, &driver, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, `UPDATE interstate_bookings SET status='expired',updated_at=$2 WHERE trip_id=$1::uuid AND status='requested' AND expires_at<=$2 RETURNING id::text`, trip, now)
	if err != nil {
		return false, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return false, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE interstate_trips SET revision=revision+1,updated_at=$2 WHERE id=$1::uuid`, trip, now)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if err = notifyInterstateRiders(ctx, tx, trip, revision+1, id, "expired", "Your seat request expired", "The driver did not answer in time. You can request seats again."); err != nil {
			return false, err
		}
	}
	if err = interstateDriverEvent(ctx, tx, driver, trip, revision+1, "expired"); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// cancelSeat releases only the authenticated Rider's confirmed, unboarded seat
// before departure. The trip lock serializes capacity with Driver acceptance.
func (a *interstateAPI) cancelSeat(c *gin.Context) {
	if uuid.Validate(c.Param("bookingID")) != nil {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			driverError(c, 400, "interstate_invalid_reason", "Choose a cancellation reason.")
			return
		}
	}
	body.Reason = strings.TrimSpace(body.Reason)
	switch body.Reason {
	case "", "Plans changed", "Found another way", "Travelling another day", "Other":
	default:
		driverError(c, 400, "interstate_invalid_reason", "Choose a cancellation reason.")
		return
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		interstateFail(c, err)
		return
	}
	defer tx.Rollback(ctx)
	var trip, driver, status, tripStatus, riderName string
	var revision int64
	var depart time.Time
	var boarded bool
	err = tx.QueryRow(ctx, `SELECT t.id::text,t.driver_id::text,t.revision,t.status,t.depart_at,b.status,b.boarded_at IS NOT NULL,b.name
 FROM interstate_trips t JOIN interstate_bookings b ON b.trip_id=t.id
 WHERE b.id=$1::uuid AND b.rider_id=$2::uuid FOR UPDATE OF t`, c.Param("bookingID"), riderAccountOwner(c)).Scan(&trip, &driver, &revision, &tripStatus, &depart, &status, &boarded, &riderName)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	if status == "removed" {
		heroData(c, gin.H{"status": "removed"})
		return
	}
	if status != "confirmed" || tripStatus != "open" || !depart.After(a.clock()) || boarded {
		driverError(c, 409, "interstate_cannot_cancel", "This seat can no longer be cancelled in the app.")
		return
	}
	_, err = tx.Exec(ctx, `UPDATE interstate_bookings SET status='removed',cancellation_reason=$2,updated_at=NOW() WHERE id=$1::uuid`, c.Param("bookingID"), body.Reason)
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE interstate_trips SET revision=revision+1 WHERE id=$1::uuid`, trip)
	}
	if err == nil {
		err = interstateDriverEvent(ctx, tx, driver, trip, revision+1, "withdrawn", gin.H{"bookingId": c.Param("bookingID"), "previousStatus": status, "riderName": riderName})
	}
	if err == nil {
		err = notifyInterstateRiders(ctx, tx, trip, revision+1, c.Param("bookingID"), "removed", "Your interstate seat was cancelled", "Your seat has been released. You can choose another trip.")
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"status": "removed"})
}

// reconfirmSeat records attendance without booking another seat or charging.
func (a *interstateAPI) reconfirmSeat(c *gin.Context) {
	if uuid.Validate(c.Param("bookingID")) != nil {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	ctx := c.Request.Context()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		interstateFail(c, err)
		return
	}
	defer tx.Rollback(ctx)
	var trip, driver, status, tripStatus string
	var revision int64
	var depart time.Time
	var responded *time.Time
	err = tx.QueryRow(ctx, `SELECT t.id::text,t.driver_id::text,t.revision,t.status,t.depart_at,b.status,b.reconfirmed_at
 FROM interstate_trips t JOIN interstate_bookings b ON b.trip_id=t.id
 WHERE b.id=$1::uuid AND b.rider_id=$2::uuid FOR UPDATE OF t`, c.Param("bookingID"), riderAccountOwner(c)).Scan(&trip, &driver, &revision, &tripStatus, &depart, &status, &responded)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	now := a.clock()
	if status != "confirmed" || tripStatus != "open" || !depart.After(now) {
		driverError(c, 409, "interstate_cannot_reconfirm", "This trip is no longer awaiting your response.")
		return
	}
	if responded != nil {
		heroData(c, gin.H{"reconfirmedAt": responded})
		return
	}
	if depart.Sub(now) > interstateReminderLead {
		driverError(c, 409, "interstate_too_early", "You can respond within 12 hours of departure.")
		return
	}
	_, err = tx.Exec(ctx, `UPDATE interstate_bookings SET reconfirmed_at=$2 WHERE id=$1::uuid`, c.Param("bookingID"), now)
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE interstate_trips SET revision=revision+1 WHERE id=$1::uuid`, trip)
	}
	if err == nil {
		err = interstateDriverEvent(ctx, tx, driver, trip, revision+1, "reconfirmed")
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"reconfirmedAt": now})
}

// riderContact exposes a Driver's number only to the owner of an active seat.
func (a *interstateAPI) riderContact(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	if uuid.Validate(c.Param("bookingID")) != nil {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	var phone string
	err := a.pool.QueryRow(c.Request.Context(), `SELECT u.phone_e164 FROM interstate_bookings b
 JOIN interstate_trips t ON t.id=b.trip_id JOIN users u ON u.id=t.driver_id
 WHERE b.id=$1::uuid AND b.rider_id=$2::uuid AND b.status IN ('confirmed','requested')
 AND t.status IN ('open','started','completed') AND COALESCE(t.completed_at,'infinity'::timestamptz)>$3
 AND u.active AND COALESCE(u.phone_e164,'')<>''`, c.Param("bookingID"), riderAccountOwner(c), a.clock().Add(-interstateContactAfter)).Scan(&phone)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "interstate_booking_not_found", "This booking was not found.")
		return
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"phone": phone})
}

func (a *interstateAPI) riderPost(ctx context.Context, id, driver string) (gin.H, error) {
	v, e := readInterstateTrip(ctx, a.pool, id, driver)
	if e != nil {
		return nil, e
	}
	name, e := interstateDriverFirstName(ctx, a.pool, driver)
	if e != nil {
		return nil, e
	}
	var vehicle, plate string
	var rating *float64
	var count int
	e = a.pool.QueryRow(ctx, `SELECT
          COALESCE(NULLIF(btrim(concat_ws(' ',v.color,v.make,v.model)),''),''),COALESCE(v.plate,''),
          (SELECT ROUND(AVG(r.rating)::numeric,1)::float8 FROM trip_ratings r JOIN trips rt ON rt.id=r.trip_id WHERE r.subject_id=$1::uuid AND r.actor_id=rt.rider_id AND rt.assigned_driver_id=$1::uuid AND rt.status='completed'),
          (SELECT COUNT(*) FROM trips WHERE assigned_driver_id=$1::uuid AND status='completed')
          FROM driver_vehicles v WHERE v.driver_id=$1::uuid`, driver).Scan(&vehicle, &plate, &rating, &count)
	if e != nil {
		return nil, e
	}
	return gin.H{"id": v.ID, "shareCode": v.ShareCode, "fromCity": v.FromCity, "toCity": v.ToCity, "fromPoint": v.FromPoint, "toPoint": v.ToPoint, "departAt": v.DepartAt, "priceNaira": v.PriceNaira, "seatsLeft": v.SeatsLeft, "requestsOpen": v.RequestsOpen, "driverFirstName": name, "vehicleName": vehicle, "vehiclePlate": plate, "rating": rating, "completedTrips": count}, nil
}

// Resolve a shared trip directly, independent of the browse-list page size.
func (a *interstateAPI) riderSharedTrip(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	code := c.Param("code")
	if !isInterstateShareCode(code) {
		driverError(c, 404, "interstate_trip_not_found", "This trip is no longer available.")
		return
	}
	policy, err := readInterstatePolicy(c.Request.Context(), a.pool)
	if err != nil {
		interstateFail(c, err)
		return
	}
	if !policy.Enabled {
		driverError(c, 404, "interstate_trip_not_found", "This trip is no longer available.")
		return
	}
	var id, driver string
	err = a.pool.QueryRow(c.Request.Context(), `SELECT t.id::text,t.driver_id::text FROM interstate_trips t WHERE t.share_code=$1 AND t.status='open' AND t.depart_at>$2 AND EXISTS(SELECT 1 FROM driver_eligibility e WHERE e.driver_id=t.driver_id AND e.eligible_to_drive)`, strings.ToUpper(code), a.clock()).Scan(&id, &driver)
	if errors.Is(err, pgx.ErrNoRows) {
		driverError(c, 404, "interstate_trip_not_found", "This trip is no longer available.")
		return
	}
	if err != nil {
		interstateFail(c, err)
		return
	}
	post, err := a.riderPost(c.Request.Context(), id, driver)
	if err != nil {
		interstateFail(c, err)
		return
	}
	heroData(c, gin.H{"trip": post})
}
