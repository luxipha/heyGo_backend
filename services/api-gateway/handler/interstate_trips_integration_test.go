package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	"github.com/luxipha/heyGo_backend/services/ride-agent-gateway/agent"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

// seedInterstateDriver makes an approved car driver, as scheduled ride tests do.
func seedInterstateDriver(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id, firstName string, seats int) {
	t.Helper()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO users(id,roles,email_verified,phone_verified_at,phone_e164)VALUES($1::uuid,ARRAY['driver'],true,NOW(),'+999'||lpad((floor(random()*999999999999)::bigint)::text,12,'0'))`, id)
	exec(`INSERT INTO driver_profiles(driver_id,display_name,manual_verification_status,admin_status,admin_reviewed_at)VALUES($1::uuid,$2,'approved','approved',NOW()+INTERVAL '1 minute')`, id, firstName+" Adeyemi")
	car := uuid.NewString()
	exec(`INSERT INTO driver_vehicle_records(id,driver_id,make,model,plate,package_slug,review_status,approval_status,approved_at,passenger_seats)VALUES($1::uuid,$2::uuid,'Toyota','Sienna',$1,'sedan','approved','approved',NOW()+INTERVAL '1 minute',$3)`, car, id, seats)
	tx, e := pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tx.Exec(ctx, `SELECT set_config('heygo.vehicle_id',$1,true)`, car); e != nil {
		t.Fatal(e)
	}
	for _, kind := range []string{"vehicle_license", "roadworthiness", "auto_insurance", "hackney_permit"} {
		if _, e = tx.Exec(ctx, `INSERT INTO driver_documents(id,driver_id,type,status,storage_key)VALUES(gen_random_uuid(),$1::uuid,$2,'approved','test')`, id, kind); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = tx.Exec(ctx, `INSERT INTO driver_inspections(id,driver_id,status,vehicle_revision)VALUES(gen_random_uuid(),$1::uuid,'completed',0)`, id); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	exec(`INSERT INTO driver_documents(id,driver_id,type,status,storage_key)VALUES(gen_random_uuid(),$1::uuid,'driver_license','approved','test')`, id)
}

func TestInterstateTripsAgainstDatabase(t *testing.T) {
	dsn := os.Getenv("INTERSTATE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("disposable interstate database required")
	}
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	pool, e := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 8})
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	if e = shareddb.Migrate(ctx, pool); e != nil {
		t.Fatal(e)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if e := pool.QueryRow(ctx, q, args...).Scan(&n); e != nil {
			t.Fatal(e)
		}
		return n
	}

	driver, other, rider, stranger := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	seedInterstateDriver(t, ctx, pool, driver, "Tunde", 4)
	seedInterstateDriver(t, ctx, pool, other, "Bola", 6)
	riderPhone := "+2348031234567"
	exec(`INSERT INTO users(id,roles,email_verified,phone_verified_at,phone_e164)VALUES($1::uuid,ARRAY['rider'],true,NOW(),$2)`, rider, riderPhone)
	exec(`INSERT INTO users(id,roles,email_verified)VALUES($1::uuid,ARRAY['rider'],true)`, stranger)
	exec(`INSERT INTO rider_profiles(rider_id,display_name)VALUES($1::uuid,'Amaka O.')`, rider)
	chidi := uuid.NewString()
	ngozi := uuid.NewString()
	exec(`INSERT INTO users(id,roles,phone_verified_at,phone_e164)VALUES($1::uuid,ARRAY['rider'],NOW(),'+2348061112222')`, ngozi)
	exec(`INSERT INTO rider_profiles(rider_id,display_name)VALUES($1::uuid,'Ngozi')`, ngozi)
	exec(`INSERT INTO users(id,roles,phone_verified_at,phone_e164)VALUES($1::uuid,ARRAY['rider'],NOW(),'+2348051112222')`, chidi)
	exec(`INSERT INTO rider_profiles(rider_id,display_name)VALUES($1::uuid,'Chidi')`, chidi)
	var eligible bool
	if e = pool.QueryRow(ctx, `SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=$1::uuid`, driver).Scan(&eligible); e != nil || !eligible {
		t.Fatalf("seeded driver not eligible: %v", e)
	}

	now := time.Now().UTC().Truncate(time.Second)
	clock := now
	api := &interstateAPI{pool: pool, now: func() time.Time { return clock }}
	api.resolvePlace = func(ctx context.Context, id string) (agent.Place, error) {
		city, name := "Lagos", "Ojota park gate"
		if id == "ibadan-gate" {
			city = "Ibadan"
			name = "Iwo Road junction"
		}
		area := interstateAreas[city]
		return agent.Place{ID: id, Name: name, Address: name + ", " + city, State: area.State, CountryCode: "ng", Location: area.Center}, nil
	}

	router := gin.New()
	group := router.Group("", func(c *gin.Context) {
		roles := []string{"driver"}
		if c.GetHeader("X-Role") == "rider" {
			roles = []string{"rider"}
		}
		c.Set("authenticated-user", gatewayauth.User{ID: c.GetHeader("X-Owner"), Roles: roles})
	})
	api.register(group)
	registerDeliveryTrackingWeb(router, fakeDeliveryTracker{}, interstateShares{pool})

	type trip struct {
		ID, Status, ShareCode, ShareURL string
		Seats, MaxSeats, SeatsBooked    int
		SeatsLeft, BoardedSeats         int
		Full                            bool
		Revision                        int64
		CashExpectedNaira               int
		DepartAt                        time.Time
		Bookings                        []struct {
			ID, Name, PhoneMasked, Status string
			Seats                         int
			Boarded                       bool
		}
	}
	call := func(method, path, owner string, body any, wantStatus int) []byte {
		t.Helper()
		var reader *bytes.Reader
		if body == nil {
			reader = bytes.NewReader(nil)
		} else {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, path, reader)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Owner", owner)
		if owner == rider || owner == stranger || owner == chidi || owner == ngozi {
			req.Header.Set("X-Role", "rider")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != wantStatus {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, wantStatus, w.Body)
		}
		return w.Body.Bytes()
	}
	errCode := func(raw []byte) string {
		var b struct{ Error struct{ Code string } }
		_ = json.Unmarshal(raw, &b)
		return b.Error.Code
	}
	tripOf := func(raw []byte) trip {
		var b struct{ Data trip }
		if e := json.Unmarshal(raw, &b); e != nil {
			t.Fatal(e)
		}
		return b.Data
	}
	post := map[string]any{"fromPlaceId": "lagos-gate", "toPlaceId": "ibadan-gate", "fromCity": "lagos", "toCity": "Ibadan", "fromPoint": "Ojota park gate", "toPoint": "Iwo Road junction",
		"departAt": now.Add(13 * time.Hour), "seats": 4, "priceNaira": 25000}

	// Off until Admin switches it on.
	exec(`INSERT INTO scheduled_ride_policies(enabled)VALUES(false)`)
	if errCode(call("POST", "/driver/interstate/trips", driver, post, 403)) != "interstate_closed" {
		t.Fatal("posted while closed")
	}
	exec(`INSERT INTO scheduled_ride_policies(enabled,interstate_enabled)VALUES(false,true)`)

	// Validation: notice, seats over the car, route.
	early := map[string]any{}
	for k, v := range post {
		early[k] = v
	}
	early["departAt"] = now.Add(11 * time.Hour)
	if errCode(call("POST", "/driver/interstate/trips", driver, early, 400)) != "interstate_departure_too_soon" {
		t.Fatal("12-hour notice not enforced")
	}
	early["departAt"], early["seats"] = now.Add(13*time.Hour), 5
	if errCode(call("POST", "/driver/interstate/trips", driver, early, 400)) != "invalid_interstate_seats" {
		t.Fatal("seats above the car's passenger seats accepted")
	}
	early["seats"], early["toCity"], early["fromCity"] = 4, "Benin", "Ibadan"
	if errCode(call("POST", "/driver/interstate/trips", driver, early, 400)) != "interstate_route_unavailable" {
		t.Fatal("non-Lagos route accepted")
	}

	// Post, then one live trip per driver.
	v := tripOf(call("POST", "/driver/interstate/trips", driver, post, 201))
	if v.Status != "open" || v.Seats != 4 || v.MaxSeats != 4 || !strings.HasPrefix(v.ShareCode, "TUN") || !strings.HasSuffix(v.ShareURL, "/t/"+v.ShareCode) {
		t.Fatalf("posted trip %+v", v)
	}
	if errCode(call("POST", "/driver/interstate/trips", driver, post, 409)) != "interstate_trip_exists" {
		t.Fatal("second live trip allowed")
	}
	if live := tripOf(call("GET", "/driver/interstate/trip", driver, nil, 200)); live.ID != v.ID {
		t.Fatal("live trip not restored")
	}
	call("GET", "/driver/interstate/trips/"+v.ID, other, nil, 404)

	// Search history is scoped to the Driver, not global.
	history := string(call("GET", "/driver/interstate/places?city=Lagos", driver, nil, 200))
	if !strings.Contains(history, "lagos-gate") {
		t.Fatal("posted pickup not saved")
	}
	history = string(call("GET", "/driver/interstate/places?city=Lagos", other, nil, 200))
	if strings.Contains(history, "lagos-gate") {
		t.Fatal("another driver's places leaked")
	}
	shared := string(call("GET", "/rider/interstate/shared/"+strings.ToLower(v.ShareCode), rider, nil, 200))
	if !strings.Contains(shared, v.ID) || !strings.Contains(shared, "Toyota Sienna") || strings.Contains(shared, "phone") || strings.Contains(shared, "bookings") {
		t.Fatalf("unsafe shared trip: %s", shared)
	}
	call("GET", "/rider/interstate/shared/"+v.ShareCode, driver, nil, 403)
	call("GET", "/rider/interstate/shared/NOPE22", rider, nil, 404)

	// Verified-phone handoff saves intent without enrolling or reserving a seat.
	call("POST", "/t/"+v.ShareCode, "", map[string]any{"seats": 2}, 401)
	call("POST", "/t/"+v.ShareCode, stranger, map[string]any{"seats": 2}, 403)
	call("POST", "/t/"+v.ShareCode, rider, map[string]any{"seats": 7}, 400)
	call("POST", "/t/"+v.ShareCode, rider, map[string]any{"seats": 5}, 409)
	var saved struct {
		Data struct {
			ID, Code string
			Seats    int
		}
	}
	_ = json.Unmarshal(call("POST", "/t/"+strings.ToLower(v.ShareCode), rider, map[string]any{"seats": 2}, 200), &saved)
	firstIntent := saved.Data.ID
	if firstIntent == "" || saved.Data.Code != v.ShareCode || saved.Data.Seats != 2 || count(`SELECT COUNT(*) FROM interstate_bookings WHERE trip_id=$1::uuid`, v.ID) != 0 {
		t.Fatal("handoff reserved seats or lost context")
	}
	pendingSelection := string(call("GET", "/rider/interstate/link-intent", rider, nil, 200))
	if !strings.Contains(pendingSelection, firstIntent) || strings.Contains(pendingSelection, riderPhone) {
		t.Fatalf("invalid pending intent %s", pendingSelection)
	}
	if strings.Contains(string(call("GET", "/rider/interstate/link-intent", ngozi, nil, 200)), firstIntent) {
		t.Fatal("another phone sees the selection")
	}
	_ = json.Unmarshal(call("POST", "/t/"+v.ShareCode, rider, map[string]any{"seats": 3}, 200), &saved)
	call("DELETE", "/rider/interstate/link-intent/"+firstIntent, rider, nil, 200)
	call("DELETE", "/rider/interstate/link-intent/"+saved.Data.ID, ngozi, nil, 200)
	if !strings.Contains(string(call("GET", "/rider/interstate/link-intent", rider, nil, 200)), saved.Data.ID) {
		t.Fatal("old or foreign acknowledgment deleted new selection")
	}
	exec(`UPDATE users SET phone_e164='+2348039876543' WHERE id=$1::uuid`, rider)
	if strings.Contains(string(call("GET", "/rider/interstate/link-intent", rider, nil, 200)), saved.Data.ID) {
		t.Fatal("selection followed a changed phone")
	}
	exec(`UPDATE users SET phone_e164=$2 WHERE id=$1::uuid`, rider, riderPhone)
	clock = now.Add(8 * 24 * time.Hour)
	if strings.Contains(string(call("GET", "/rider/interstate/link-intent", rider, nil, 200)), saved.Data.ID) {
		t.Fatal("expired selection restored")
	}
	clock = now
	call("DELETE", "/rider/interstate/link-intent/"+saved.Data.ID, rider, nil, 200)
	if strings.Contains(string(call("GET", "/rider/interstate/link-intent", rider, nil, 200)), saved.Data.ID) {
		t.Fatal("selection was not acknowledged")
	}
	base := "/driver/interstate/trips/" + v.ID
	call("POST", base+"/bookings", driver, map[string]any{"name": "Manual", "phone": "08031234567", "seats": 1}, 410)
	request := func(tripID, owner string, n int) string {
		t.Helper()
		var result struct{ Data struct{ ID, Status string } }
		_ = json.Unmarshal(call("POST", "/rider/interstate/trips/"+tripID+"/requests", owner, map[string]any{"seats": n, "note": "At Ojota gate"}, 201), &result)
		if result.Data.Status != "requested" {
			t.Fatal("request already confirmed")
		}
		return result.Data.ID
	}
	amaka := request(v.ID, rider, 2)
	v = tripOf(call("GET", base, driver, nil, 200))
	if v.SeatsBooked != 0 || v.SeatsLeft != 4 || v.CashExpectedNaira != 0 || len(v.Bookings) != 1 {
		t.Fatalf("pending consumed capacity: %+v", v)
	}
	call("POST", base+"/requests/"+amaka+"/accept", other, nil, 404)
	// A retry is idempotent and cannot change the original request's seat count.
	var retry struct{ Data struct{ ID string } }
	_ = json.Unmarshal(call("POST", "/rider/interstate/trips/"+v.ID+"/requests", rider, map[string]any{"seats": 1}, 200), &retry)
	if retry.Data.ID != amaka {
		t.Fatal("duplicate request")
	}
	call("GET", base+"/contact/"+amaka, driver, nil, 200)
	v = tripOf(call("POST", base+"/requests/"+amaka+"/accept", driver, nil, 200))
	if v.SeatsBooked != 2 || v.SeatsLeft != 2 || v.CashExpectedNaira != 50000 || v.Bookings[0].Name != "Amaka O." || v.Bookings[0].PhoneMasked != "0803 *** 4567" {
		t.Fatalf("accepted %+v", v)
	}
	call("DELETE", "/rider/interstate/requests/"+amaka, rider, nil, 409)
	if count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate seat is booked'`, rider) != 1 {
		t.Fatal("acceptance notification")
	}
	pending := request(v.ID, chidi, 2)
	competing := request(v.ID, ngozi, 2)
	if errCode(call("POST", base+"/requests/"+pending+"/accept", driver, map[string]any{"revision": v.Revision - 1}, 409)) != "interstate_stale" {
		t.Fatal("stale accept")
	}
	v = tripOf(call("POST", base+"/requests/"+pending+"/accept", driver, nil, 200))
	if !v.Full || v.SeatsLeft != 0 {
		t.Fatalf("car not full %+v", v)
	}
	call("POST", "/rider/interstate/trips/"+v.ID+"/requests", stranger, map[string]any{"seats": 1}, 403)
	if errCode(call("PATCH", base, driver, map[string]any{"seats": 3}, 400)) != "invalid_interstate_seats" {
		t.Fatal("seats cut below bookings")
	}
	public := string(call("GET", "/rider/interstate/trips", stranger, nil, 200))
	if strings.Contains(public, "Amaka") || strings.Contains(public, "phone") || strings.Contains(public, "bookings") {
		t.Fatal("passenger data leaked")
	}
	call("POST", base+"/requests/"+competing+"/accept", driver, nil, 409)
	call("POST", base+"/requests/"+competing+"/decline", driver, nil, 200)
	// The rider sees the seat; another rider does not.
	var seats struct {
		Data struct {
			Seats []struct {
				ID, DriverFirstName, Status, FromCity, ToCity string
				Seats, PriceNaira                             int
			}
		}
	}
	_ = json.Unmarshal(call("GET", "/rider/interstate/seats", rider, nil, 200), &seats)
	if len(seats.Data.Seats) != 1 || seats.Data.Seats[0].ID != amaka || seats.Data.Seats[0].DriverFirstName != "Tunde" || seats.Data.Seats[0].Seats != 2 || seats.Data.Seats[0].Status != "confirmed" {
		t.Fatalf("rider seats %+v", seats)
	}
	_ = json.Unmarshal(call("GET", "/rider/interstate/seats", stranger, nil, 200), &seats)
	if len(seats.Data.Seats) != 0 {
		t.Fatal("stranger sees a seat")
	}

	// Editing the time tells booked riders.
	v = tripOf(call("PATCH", base, driver, map[string]any{"departAt": now.Add(14 * time.Hour), "priceNaira": 24000}, 200))
	if count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate trip changed'`, rider) != 1 {
		t.Fatal("rider not told about the new time")
	}

	// The share page shows the trip, never phone numbers.
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/t/"+strings.ToLower(v.ShareCode), nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Lagos → Ibadan") || !strings.Contains(w.Body.String(), "This car is full.") || strings.Contains(w.Body.String(), "0803") {
		t.Fatalf("share page %d %s", w.Code, w.Body)
	}

	// The driver can call a booking.
	var contact struct{ Data struct{ Phone string } }
	_ = json.Unmarshal(call("GET", base+"/contact/"+amaka, driver, nil, 200), &contact)
	if contact.Data.Phone != riderPhone {
		t.Fatal("contact phone")
	}
	call("GET", base+"/contact/"+amaka, other, nil, 404)

	// Trip day: boarding and starting wait for the departure day.
	clock = time.Date(v.DepartAt.In(lagosTime).Year(), v.DepartAt.In(lagosTime).Month(), v.DepartAt.In(lagosTime).Day(), 0, 0, 0, 0, lagosTime).Add(-time.Minute)
	if errCode(call("POST", base+"/start", driver, nil, 409)) != "interstate_not_trip_day" {
		t.Fatal("started before the day")
	}
	// At departure is always on the trip day, including departures just after midnight.
	clock = v.DepartAt
	v = tripOf(call("POST", base+"/boarding", driver, map[string]any{"bookingId": amaka, "boarded": true}, 200))
	if v.BoardedSeats != 2 {
		t.Fatal("boarding")
	}
	call("POST", "/rider/interstate/seats/"+amaka+"/cancel", rider, nil, 409)
	v = tripOf(call("POST", base+"/start", driver, nil, 200))
	if v.Status != "started" || count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate trip has started'`, rider) != 1 {
		t.Fatal("start")
	}
	call("POST", "/rider/interstate/seats/"+amaka+"/cancel", rider, nil, 409)
	if errCode(call("POST", base+"/cancel", driver, nil, 409)) != "interstate_trip_started" {
		t.Fatal("cancelled a started trip")
	}
	v = tripOf(call("POST", base+"/complete", driver, nil, 200))
	if v.Status != "completed" || count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate trip is complete'`, rider) != 1 {
		t.Fatal("complete")
	}
	var finished struct {
		Data struct{ Seats []interstateRiderSeat }
	}
	_ = json.Unmarshal(call("GET", "/rider/interstate/seats/"+amaka, rider, nil, 200), &finished)
	if len(finished.Data.Seats) != 1 || finished.Data.Seats[0].TripStatus != "completed" || finished.Data.Seats[0].CompletedAt == nil || finished.Data.Seats[0].VehicleName == "" || len(finished.Data.Seats[0].BookingReference) != 8 {
		t.Fatal("completed booking lost state or vehicle metadata")
	}
	call("POST", base+"/feedback", driver, map[string]any{"rating": 3}, 200)
	call("GET", "/driver/interstate/trip", driver, nil, 404)
	_ = json.Unmarshal(call("GET", "/rider/interstate/seats", rider, nil, 200), &seats)
	if len(seats.Data.Seats) != 0 {
		t.Fatal("finished trip still listed")
	}

	// Return trip, then cancel it: bookings are cancelled and riders told.
	clock = now
	back := map[string]any{"fromPlaceId": "ibadan-gate", "toPlaceId": "lagos-gate", "fromCity": "Ibadan", "toCity": "Lagos", "fromPoint": "Iwo Road junction", "toPoint": "Ojota park gate",
		"departAt": now.Add(36 * time.Hour), "seats": 4, "priceNaira": 25000, "returnOfTripId": v.ID}
	r := tripOf(call("POST", "/driver/interstate/trips", driver, back, 201))
	rbase := "/driver/interstate/trips/" + r.ID
	rid := request(r.ID, rider, 1)
	r = tripOf(call("POST", rbase+"/requests/"+rid+"/accept", driver, nil, 200))
	r = tripOf(call("POST", rbase+"/cancel", driver, map[string]any{"revision": r.Revision}, 200))
	if r.Status != "cancelled" || r.Bookings[0].Status != "cancelled" || count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate trip was cancelled'`, rider) != 1 {
		t.Fatalf("cancel %+v", r)
	}
	call("GET", "/rider/interstate/shared/"+r.ShareCode, rider, nil, 404)
	call("GET", "/rider/interstate/seats/"+rid, rider, nil, 200)
	call("GET", "/rider/interstate/seats/"+rid, stranger, nil, 404)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/t/"+r.ShareCode, nil))
	if !strings.Contains(w.Body.String(), "This trip was cancelled.") {
		t.Fatal("cancelled share page")
	}

	// Reminders go to the driver and booked riders once, about 12 hours out.
	o := tripOf(call("POST", "/driver/interstate/trips", other, post, 201))
	// Withdrawal is owned by the requesting Rider and leaves capacity intact.
	withdrawn := request(o.ID, chidi, 1)
	call("DELETE", "/rider/interstate/requests/"+withdrawn, ngozi, nil, 404)
	call("DELETE", "/rider/interstate/requests/"+withdrawn, chidi, nil, 200)
	if count(`SELECT COUNT(*) FROM driver_notifications WHERE driver_id=$1::uuid AND data->>'bookingId'=$2 AND data->>'previousStatus'='requested' AND COALESCE(data->>'riderName','')<>''`, other, withdrawn) != 1 {
		t.Fatal("withdrawal card context missing")
	}
	if count(`SELECT COUNT(*) FROM driver_notifications WHERE driver_id=$1::uuid AND title='Interstate booking cancelled' AND data->>'tripId'=$2 AND data->>'eventType'='interstate.event.withdrawn'`, other, o.ID) != 1 {
		t.Fatal("Driver withdrawal notification missing or wrong destination")
	}
	// Confirmed cancellation is owner-only, idempotent and returns capacity.
	cancelID := request(o.ID, chidi, 1)
	call("POST", "/driver/interstate/trips/"+o.ID+"/requests/"+cancelID+"/accept", other, nil, 200)
	if count(`SELECT COUNT(*) FROM interstate_bookings WHERE id=$1::uuid AND accepted_at IS NOT NULL`, cancelID) != 1 {
		t.Fatal("missing acceptance timestamp")
	}
	call("POST", "/rider/interstate/seats/"+cancelID+"/cancel", ngozi, nil, 404)
	call("GET", "/rider/interstate/seats/"+cancelID, ngozi, nil, 404)
	call("GET", "/rider/interstate/seats/"+cancelID+"/contact", ngozi, nil, 404)
	exec(`UPDATE users SET phone_e164='+2348098765432' WHERE id=$1::uuid`, other)
	call("GET", "/rider/interstate/seats/"+cancelID+"/contact", chidi, nil, 200)
	call("POST", "/rider/interstate/seats/"+cancelID+"/cancel", chidi, map[string]any{"reason": "unsupported"}, 400)
	call("POST", "/rider/interstate/seats/"+cancelID+"/cancel", chidi, map[string]any{"reason": "Plans changed"}, 200)
	if count(`SELECT COUNT(*) FROM driver_notifications WHERE driver_id=$1::uuid AND data->>'bookingId'=$2 AND data->>'previousStatus'='confirmed' AND COALESCE(data->>'riderName','')<>''`, other, cancelID) != 1 {
		t.Fatal("confirmed cancellation card context missing")
	}
	if count(`SELECT COUNT(*) FROM interstate_bookings WHERE id=$1::uuid AND cancellation_reason='Plans changed'`, cancelID) != 1 {
		t.Fatal("cancellation reason not persisted")
	}
	call("GET", "/rider/interstate/seats/"+cancelID, chidi, nil, 200)
	call("GET", "/rider/interstate/seats/"+cancelID+"/contact", chidi, nil, 404)
	call("POST", "/rider/interstate/seats/"+cancelID+"/cancel", chidi, nil, 200)
	if count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate seat was cancelled'`, chidi) != 1 {
		t.Fatal("cancel notification missing or duplicated")
	}
	cancelledTrip := tripOf(call("GET", "/driver/interstate/trips/"+o.ID, other, nil, 200))
	if cancelledTrip.SeatsBooked != 0 || cancelledTrip.SeatsLeft != 4 {
		t.Fatal("cancelled seat still consumes capacity")
	}

	expired := request(o.ID, chidi, 1)
	if _, e = expireInterstateRequests(ctx, pool, now.Add(3*time.Hour)); e != nil {
		t.Fatal(e)
	}
	if count(`SELECT COUNT(*) FROM interstate_bookings WHERE id=$1::uuid AND status='expired'`, expired) != 1 {
		t.Fatal("request did not expire")
	}
	if count(`SELECT COUNT(*) FROM driver_notifications WHERE driver_id=$1::uuid AND title='Interstate request expired' AND data->>'tripId'=$2 AND data->>'eventType'='interstate.event.expired'`, other, o.ID) != 1 {
		t.Fatal("Driver expiry notification missing or wrong destination")
	}
	call("POST", "/driver/interstate/trips/"+o.ID+"/requests/"+expired+"/accept", other, nil, 409)
	oid := request(o.ID, rider, 1)
	call("POST", "/driver/interstate/trips/"+o.ID+"/requests/"+oid+"/accept", other, nil, 200)
	call("POST", "/rider/interstate/seats/"+oid+"/reconfirm", rider, nil, 409)

	if e = RunInterstateJobsOnce(ctx, pool, now); e != nil {
		t.Fatal(e)
	}
	if count(`SELECT COUNT(*) FROM interstate_trips WHERE id=$1::uuid AND reminder_sent_at IS NULL`, o.ID) != 1 {
		t.Fatal("reminded too early")
	}
	for i := 0; i < 2; i++ {
		if e = RunInterstateJobsOnce(ctx, pool, now.Add(2*time.Hour)); e != nil {
			t.Fatal(e)
		}
	}
	if count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate trip is coming up'`, rider) != 1 ||
		count(`SELECT COUNT(*) FROM driver_notifications WHERE driver_id=$1::uuid AND title='Your interstate trip is coming up'`, other) != 1 {
		t.Fatal("reminders")
	}
	clock = now.Add(2 * time.Hour)
	call("POST", "/rider/interstate/seats/"+oid+"/reconfirm", stranger, nil, 404)
	beforeResponse := tripOf(call("GET", "/driver/interstate/trips/"+o.ID, other, nil, 200))
	call("POST", "/rider/interstate/seats/"+oid+"/reconfirm", rider, nil, 200)
	call("POST", "/rider/interstate/seats/"+oid+"/reconfirm", rider, nil, 200)
	afterResponse := tripOf(call("GET", "/driver/interstate/trips/"+o.ID, other, nil, 200))
	if afterResponse.Revision != beforeResponse.Revision+1 || afterResponse.SeatsBooked != beforeResponse.SeatsBooked {
		t.Fatal("attendance response changed capacity or replayed")
	}
	if count(`SELECT COUNT(*) FROM interstate_bookings WHERE id=$1::uuid AND reconfirmed_at IS NOT NULL AND status='confirmed'`, oid) != 1 {
		t.Fatal("attendance response not persisted")
	}
	call("PATCH", "/driver/interstate/trips/"+o.ID, other, map[string]any{"departAt": now.Add(15 * time.Hour)}, 200)
	if count(`SELECT COUNT(*) FROM interstate_bookings WHERE id=$1::uuid AND reconfirmed_at IS NULL AND status='confirmed'`, oid) != 1 {
		t.Fatal("attendance response survived a departure change")
	}
	clock = now
	// Never started: closed a day after departure, so the driver can post again.
	if e = RunInterstateJobsOnce(ctx, pool, now.Add(40*time.Hour)); e != nil {
		t.Fatal(e)
	}
	if count(`SELECT COUNT(*) FROM interstate_trips WHERE id=$1::uuid AND status='cancelled'`, o.ID) != 1 {
		t.Fatal("stale trip left open")
	}

	// A suspended driver cannot post.
	exec(`UPDATE driver_profiles SET suspended=TRUE WHERE driver_id=$1::uuid`, other)
	if code := errCode(call("POST", "/driver/interstate/trips", other, post, 403)); code != "interstate_not_eligible" && code != "interstate_partner_suspended" {
		t.Fatalf("suspended driver posted: %s", code)
	}
	fmt.Fprintln(os.Stderr, "interstate integration: ok")
}
