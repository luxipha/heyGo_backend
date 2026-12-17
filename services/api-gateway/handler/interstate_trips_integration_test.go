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
	var eligible bool
	if e = pool.QueryRow(ctx, `SELECT eligible_to_drive FROM driver_eligibility WHERE driver_id=$1::uuid`, driver).Scan(&eligible); e != nil || !eligible {
		t.Fatalf("seeded driver not eligible: %v", e)
	}

	now := time.Now().UTC().Truncate(time.Second)
	clock := now
	api := &interstateAPI{pool: pool, now: func() time.Time { return clock }}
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
		if owner == rider || owner == stranger {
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
	post := map[string]any{"fromCity": "lagos", "toCity": "Enugu", "fromPoint": "Ojota park gate", "toPoint": "Holy Ghost junction",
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
	early["seats"], early["toCity"], early["fromCity"] = 4, "Benin", "Enugu"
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

	// Bookings: the rider's phone links the seat; a stranger's does not.
	base := "/driver/interstate/trips/" + v.ID
	if errCode(call("POST", base+"/bookings", driver, map[string]any{"name": "Amaka O.", "phone": "12345", "seats": 1}, 400)) != "invalid_interstate_phone" {
		t.Fatal("bad phone accepted")
	}
	v = tripOf(call("POST", base+"/bookings", driver, map[string]any{"name": "Amaka O.", "phone": "0803 123 4567", "seats": 2}, 200))
	if v.SeatsBooked != 2 || v.SeatsLeft != 2 || v.Full || len(v.Bookings) != 1 || v.Bookings[0].PhoneMasked != "0803 *** 4567" || v.CashExpectedNaira != 50000 {
		t.Fatalf("after booking %+v", v)
	}
	amaka := v.Bookings[0].ID
	if count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate seat is booked' AND message LIKE 'Tunde booked you 2 seats from Lagos to Enugu,%'`, rider) != 1 {
		t.Fatal("rider not told about the booking")
	}
	if errCode(call("POST", base+"/bookings", driver, map[string]any{"revision": v.Revision - 1, "name": "Chidi", "phone": "08051112222", "seats": 1}, 409)) != "interstate_stale" {
		t.Fatal("stale revision accepted")
	}
	if errCode(call("POST", base+"/bookings", driver, map[string]any{"name": "Chidi", "phone": "08051112222", "seats": 3}, 409)) != "interstate_not_enough_seats" {
		t.Fatal("overbooked")
	}
	v = tripOf(call("POST", base+"/bookings", driver, map[string]any{"name": "Chidi", "phone": "08051112222", "seats": 2}, 200))
	if !v.Full || v.SeatsLeft != 0 {
		t.Fatalf("car not full %+v", v)
	}
	if errCode(call("POST", base+"/bookings", driver, map[string]any{"name": "Ngozi", "phone": "08061112222", "seats": 1}, 409)) != "interstate_trip_full" {
		t.Fatal("booked a full car")
	}
	if errCode(call("PATCH", base, driver, map[string]any{"seats": 3}, 400)) != "invalid_interstate_seats" {
		t.Fatal("seats cut below bookings")
	}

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
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Lagos → Enugu") || !strings.Contains(w.Body.String(), "This car is full.") || strings.Contains(w.Body.String(), "0803") {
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
	clock = v.DepartAt.Add(-30 * time.Minute)
	v = tripOf(call("POST", base+"/boarding", driver, map[string]any{"bookingId": amaka, "boarded": true}, 200))
	if v.BoardedSeats != 2 {
		t.Fatal("boarding")
	}
	v = tripOf(call("POST", base+"/start", driver, nil, 200))
	if v.Status != "started" || count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate trip has started'`, rider) != 1 {
		t.Fatal("start")
	}
	if errCode(call("POST", base+"/cancel", driver, nil, 409)) != "interstate_trip_started" {
		t.Fatal("cancelled a started trip")
	}
	v = tripOf(call("POST", base+"/complete", driver, nil, 200))
	if v.Status != "completed" {
		t.Fatal("complete")
	}
	call("POST", base+"/feedback", driver, map[string]any{"rating": 3}, 200)
	call("GET", "/driver/interstate/trip", driver, nil, 404)
	_ = json.Unmarshal(call("GET", "/rider/interstate/seats", rider, nil, 200), &seats)
	if len(seats.Data.Seats) != 0 {
		t.Fatal("finished trip still listed")
	}

	// Return trip, then cancel it: bookings are cancelled and riders told.
	clock = now
	back := map[string]any{"fromCity": "Enugu", "toCity": "Lagos", "fromPoint": "Holy Ghost junction", "toPoint": "Ojota park gate",
		"departAt": now.Add(36 * time.Hour), "seats": 4, "priceNaira": 25000, "returnOfTripId": v.ID}
	r := tripOf(call("POST", "/driver/interstate/trips", driver, back, 201))
	rbase := "/driver/interstate/trips/" + r.ID
	r = tripOf(call("POST", rbase+"/bookings", driver, map[string]any{"name": "Amaka O.", "phone": "+2348031234567", "seats": 1}, 200))
	r = tripOf(call("POST", rbase+"/cancel", driver, map[string]any{"revision": r.Revision}, 200))
	if r.Status != "cancelled" || r.Bookings[0].Status != "cancelled" || count(`SELECT COUNT(*) FROM rider_notifications WHERE rider_id=$1::uuid AND title='Your interstate trip was cancelled'`, rider) != 1 {
		t.Fatalf("cancel %+v", r)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/t/"+r.ShareCode, nil))
	if !strings.Contains(w.Body.String(), "This trip was cancelled.") {
		t.Fatal("cancelled share page")
	}

	// Reminders go to the driver and booked riders once, about 12 hours out.
	o := tripOf(call("POST", "/driver/interstate/trips", other, post, 201))
	call("POST", "/driver/interstate/trips/"+o.ID+"/bookings", other, map[string]any{"name": "Amaka", "phone": "08031234567", "seats": 1}, 200)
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
	// Never started: closed a day after departure, so the driver can post again.
	if e = RunInterstateJobsOnce(ctx, pool, now.Add(13*time.Hour+25*time.Hour)); e != nil {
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
