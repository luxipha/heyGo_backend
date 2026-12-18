package handler

import (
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
	"github.com/jackc/pgx/v5"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"github.com/luxipha/heyGo_backend/shared/geo"
	"github.com/luxipha/heyGo_backend/shared/messaging"
)

func TestRiderHomeOwnershipRecoveryAndAvailability(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: url, MaxConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	// Roll back all fixtures, including immutable policies and append-only records.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	rider, other, driver, creator, approver := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, id := range []string{rider, other, driver} {
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles,phone_verified_at) VALUES($1::UUID,$1,$1,ARRAY['rider','driver'],NOW())`, id)
	}
	exec(`UPDATE users SET phone_e164=$2 WHERE id=$1::uuid`, driver, fmt.Sprintf("+23480%08d", uint64(time.Now().UnixNano())%100000000))
	for _, id := range []string{creator, approver} {
		exec(`INSERT INTO admin_users(id,username,password_hash) VALUES($1::UUID,$1,'test')`, id)
	}
	market := "J03_" + uuid.NewString()
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at) VALUES($1::UUID,'market',$2,$2,1,ST_GeomFromText('MULTIPOLYGON(((3.8 6.8,4.0 6.8,4.0 7.0,3.8 7.0,3.8 6.8)))',4326),'approved',NOW()-INTERVAL '1 day',$3::UUID,$4::UUID,NOW())`, uuid.NewString(), market, creator, approver)
	pricing := uuid.NewString()
	exec(`INSERT INTO pricing_versions(id,market_code,version,status,effective_from,created_by,approved_by,approved_at) VALUES($1::UUID,$2,1,'approved',NOW()-INTERVAL '1 day',$3::UUID,$4::UUID,NOW())`, pricing, market, creator, approver)
	exec(`INSERT INTO pricing_package_rates VALUES($1::UUID,'sedan',10000,100,100)`, pricing)
	exec(`INSERT INTO operating_balance_policies(id,market_code,version,minimum_kobo,warning_kobo,allow_negative,maximum_negative_kobo,status,effective_from,created_by,approved_by,approved_at) VALUES($1::UUID,$2,1,1,1,FALSE,0,'approved',NOW()-INTERVAL '1 day',$3::UUID,$4::UUID,NOW())`, uuid.NewString(), market, creator, approver)
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status,admin_status,admin_reviewed_at) VALUES($1::UUID,'approved','approved',NOW()+INTERVAL '1 second')`, driver)
	exec(`INSERT INTO driver_vehicles(driver_id,package_slug,make,model,color,plate,review_status,approval_status)VALUES($1::uuid,'sedan','Audi','A4','Black','TEST','approved','approved')`, driver)
	for _, kind := range []string{"driver_license", "vehicle_license", "roadworthiness", "auto_insurance", "hackney_permit"} {
		exec(`INSERT INTO driver_documents(id,driver_id,type,status,storage_key,expires_at) VALUES($1::UUID,$2::UUID,$3,'approved','test',NOW()+INTERVAL '1 day')`, uuid.NewString(), driver, kind)
	}
	exec(`INSERT INTO driver_inspections(id,driver_id,status) VALUES($1::UUID,$2::UUID,'completed')`, uuid.NewString(), driver)
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status,available,online_requested,online_market_code,location) VALUES($1::UUID,'Verified Driver','TEST','sedan','available',TRUE,TRUE,$2,ST_SetSRID(ST_MakePoint(3.9,6.9),4326)::geography)`, driver, market)
	exec(`INSERT INTO driver_live_locations(driver_id,location) SELECT id,location FROM drivers WHERE id=$1::UUID`, driver)
	exec(`INSERT INTO driver_socket_sessions VALUES($1::UUID,$2::UUID,NOW()+INTERVAL '1 hour')`, driver, uuid.NewString())
	exec(`INSERT INTO driver_operating_accounts(driver_id,balance_kobo) VALUES($1::UUID,1)`, driver)
	api := &riderHomeAPI{pool: tx}
	call := func(path, user string, handler gin.HandlerFunc, tripID string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("GET", path, nil)
		c.Params = gin.Params{{Key: "tripID", Value: tripID}}
		c.Set("authenticated-user", gatewayauth.User{ID: user, Roles: []string{"rider"}})
		handler(c)
		return rec
	}
	active := call("/rider/trips/active", rider, api.activeTrip, "")
	if active.Code != 200 || !strings.Contains(active.Body.String(), `"trip":null`) {
		t.Fatalf("no active trip: %s", active.Body.String())
	}
	fare, trip := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route,pickup,destination) VALUES($1::UUID,$2::UUID,'sedan',10000,'{}',ST_SetSRID(ST_MakePoint(3.9,6.9),4326)::geography,ST_SetSRID(ST_MakePoint(3.91,6.91),4326)::geography)`, fare, rider)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,assigned_driver_id,status) VALUES($1::UUID,$2::UUID,$3::UUID,$4::UUID,'assigned')`, trip, rider, fare, driver)
	// A delivery must remain addressable, but must never become the passenger active trip.
	exec(`UPDATE ride_fares SET package_slug='logistics' WHERE id=$1::uuid`, fare)
	if rec := call("/rider/trips/active", rider, api.activeTrip, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"trip":null`) {
		t.Fatal("delivery leaked into passenger recovery", rec.Body.String())
	}
	if rec := call("/rider/trips/"+trip, rider, api.tripDetail, trip); rec.Code != 200 || !strings.Contains(rec.Body.String(), trip) {
		t.Fatal("delivery detail became inaccessible", rec.Body.String())
	}
	exec(`UPDATE ride_fares SET package_slug='sedan' WHERE id=$1::uuid`, fare)
	var driverPhone string
	if err := tx.QueryRow(ctx, `SELECT phone_e164 FROM users WHERE id=$1::uuid`, driver).Scan(&driverPhone); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"pending", "assigned", "accepted", "arrived", "started", "completed", "cancelled"} {
		exec(`UPDATE trips SET status=$2 WHERE id=$1::uuid`, trip, state)
		rec := call("/rider/trips/"+trip+"/driver-contact", rider, api.driverContact, trip)
		allowed := state == "accepted" || state == "arrived" || state == "started"
		if rec.Code != 200 || strings.Contains(rec.Body.String(), driverPhone) != allowed || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("contact %s: %d %s", state, rec.Code, rec.Body.String())
		}
		if foreign := call("/rider/trips/"+trip+"/driver-contact", other, api.driverContact, trip); foreign.Code != 404 || strings.Contains(foreign.Body.String(), driverPhone) {
			t.Fatalf("foreign contact disclosed: %s", foreign.Body.String())
		}
	}
	exec(`UPDATE trips SET status='accepted' WHERE id=$1::uuid`, trip)
	for _, change := range []string{"phone_verified_at=NULL", "phone_e164=NULL", "active=FALSE"} {
		exec(`UPDATE users SET `+change+` WHERE id=$1::uuid`, driver)
		rec := call("/rider/trips/"+trip+"/driver-contact", rider, api.driverContact, trip)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"contact":null`) {
			t.Fatalf("unavailable contact %s: %s", change, rec.Body.String())
		}
		exec(`UPDATE users SET active=TRUE,phone_verified_at=NOW(),phone_e164=$2 WHERE id=$1::uuid`, driver, driverPhone)
	}
	if rec := call("/rider/trips/"+uuid.NewString()+"/driver-contact", rider, api.driverContact, uuid.NewString()); rec.Code != 404 {
		t.Fatal("missing trip contact", rec.Code)
	}
	exec(`UPDATE trips SET status='assigned' WHERE id=$1::uuid`, trip)
	category := map[string]any{}
	if err := enrichFareCategory(ctx, tx, fare, rider, category); err != nil || category["displayName"] != "Sedan" || category["passengers"] != 4 {
		t.Fatalf("fare catalogue fields: %v err=%v", category, err)
	}
	if err := enrichFareCategory(ctx, tx, fare, other, map[string]any{}); err == nil {
		t.Fatal("foreign fare category enrichment allowed")
	}
	for _, status := range []string{"pending", "assigned", "accepted", "arrived", "started"} {
		exec(`UPDATE trips SET status=$2 WHERE id=$1::UUID`, trip, status)
		response := call("/rider/trips/active", rider, api.activeTrip, "")
		if response.Code != 200 || !strings.Contains(response.Body.String(), trip) {
			t.Fatalf("recover %s: %s", status, response.Body.String())
		}
		if !strings.Contains(response.Body.String(), `"packageName":"Sedan"`) {
			t.Fatalf("trip must expose catalogue category name: %s", response.Body.String())
		}
		if (status == "pending" || status == "assigned") && !strings.Contains(response.Body.String(), `"driver":null`) {
			t.Fatal("offered driver was disclosed before acceptance")
		}
	}
	exec(`INSERT INTO driver_assignments(trip_id,driver_id,attempt,status,expires_at,responded_at,trip_payload) VALUES($1::UUID,$2::UUID,1,'accepted',NOW()+INTERVAL '1 hour',NOW(),'{}')`, trip, driver)
	// The rider badge must use the same eligibility value as Driver onboarding,
	// including removal when identity approval is withdrawn.
	exec(`SAVEPOINT rider_badge`)
	exec(`UPDATE driver_vehicle_records SET approved_at=NOW()+INTERVAL '1 hour' WHERE driver_id=$1::uuid`, driver)
	exec(`UPDATE driver_profiles SET admin_reviewed_at=NOW()+INTERVAL '1 hour' WHERE driver_id=$1::uuid`, driver)
	for _, manualStatus := range []string{"approved", "pending"} {
		exec(`UPDATE driver_profiles SET manual_verification_status=$2 WHERE driver_id=$1::uuid`, driver, manualStatus)
		var eligible bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(eligible_to_drive,FALSE) FROM driver_eligibility WHERE driver_id=$1::uuid`, driver).Scan(&eligible); err != nil {
			t.Fatal(err)
		}
		if eligible != (manualStatus == "approved") {
			t.Fatalf("badge fixture eligibility for %s: %t", manualStatus, eligible)
		}
		for _, status := range []string{"assigned", "accepted", "arrived", "started", "completed"} {
			exec(`UPDATE trips SET status=$2 WHERE id=$1::uuid`, trip, status)
			rec := call("/rider/trips/"+trip, rider, api.tripDetail, trip)
			var payload struct {
				Data struct {
					Driver *struct {
						Verified *bool `json:"verified"`
					} `json:"driver"`
				} `json:"data"`
			}
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &payload) != nil {
				t.Fatalf("badge snapshot: %d %s", rec.Code, rec.Body.String())
			}
			if status == "assigned" {
				if payload.Data.Driver != nil {
					t.Fatal("driver disclosed before acceptance")
				}
			} else if payload.Data.Driver == nil || payload.Data.Driver.Verified == nil || *payload.Data.Driver.Verified != eligible {
				t.Fatalf("badge diverges from Driver eligibility for %s/%s: %s", status, manualStatus, rec.Body.String())
			}
		}
	}
	exec(`ROLLBACK TO SAVEPOINT rider_badge`)
	exec(`SAVEPOINT rider_name`)
	exec(`UPDATE trips SET status='accepted' WHERE id=$1::uuid`, trip)
	exec(`INSERT INTO driver_identity_profiles(driver_id,first_name,last_name) VALUES($1::uuid,'Ada','Okafor')`, driver)
	for _, tc := range []struct{ name, identityStatus, display, want string }{
		{"  Chosen Name  ", "approved", "Profile Name", "Chosen Name"},
		{"  ", "approved", "Profile Name", "Ada Okafor"},
		{"", "pending", " Profile Name ", "Profile Name"},
		{"", "rejected", "Profile Name", "Profile Name"},
		{"", "pending", "  ", ""},
	} {
		exec(`UPDATE drivers SET name=$2 WHERE id=$1::uuid`, driver, tc.name)
		exec(`UPDATE driver_profiles SET manual_verification_status=$2,display_name=$3 WHERE driver_id=$1::uuid`, driver, tc.identityStatus, tc.display)
		rec := call("/rider/trips/"+trip, rider, api.tripDetail, trip)
		var payload struct {
			Data struct {
				Driver struct {
					Name string `json:"name"`
				} `json:"driver"`
			} `json:"data"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &payload) != nil || payload.Data.Driver.Name != tc.want {
			t.Fatalf("driver name fallback %+v: %s", tc, rec.Body.String())
		}
	}
	exec(`ROLLBACK TO SAVEPOINT rider_name`)
	// Rider receives only the approved front photo of the accepted car.
	store := newPrivacyMemoryStore()
	api.files = store
	front := "rider-front-" + uuid.NewString()
	for _, angle := range []string{"front", "vin", "front_interior"} {
		key := "private-" + angle
		if angle == "front" {
			key = front
		}
		exec(`INSERT INTO driver_vehicle_photos(id,driver_id,vehicle_revision,angle,storage_key,content_type,size_bytes,uploaded_by,uploader_type) SELECT gen_random_uuid(),$1::uuid,inspection_revision,$2,$3,'image/png',1,$1::uuid,'driver' FROM driver_vehicles WHERE driver_id=$1::uuid`, driver, angle, key)
	}
	photo := call("/rider/trips/"+trip, rider, api.tripDetail, trip)
	if photo.Code != 200 || !strings.Contains(photo.Body.String(), front) || strings.Contains(photo.Body.String(), "private-vin") || strings.Contains(photo.Body.String(), "private-front_interior") || store.presignTTL != 2*time.Minute || photo.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("approved assigned vehicle photo unavailable or private evidence leaked: %s", photo.Body.String())
	}
	beforePhoto := store.presignCount
	if foreign := call("/rider/trips/"+trip, other, api.tripDetail, trip); foreign.Code != 404 || store.presignCount != beforePhoto {
		t.Fatal("foreign rider could sign vehicle media")
	}
	exec(`UPDATE driver_vehicles SET review_status='pending' WHERE driver_id=$1::uuid`, driver)
	if unavailable := call("/rider/trips/"+trip, rider, api.tripDetail, trip); strings.Contains(unavailable.Body.String(), front) {
		t.Fatal("unapproved vehicle photo exposed")
	}
	exec(`UPDATE driver_vehicles SET review_status='approved' WHERE driver_id=$1::uuid`, driver)
	for _, status := range []string{"accepted", "arrived", "started"} {
		exec(`UPDATE trips SET status=$2 WHERE id=$1::UUID`, trip, status)
		at := time.Now().UTC()
		if err := appendRiderLocation(ctx, tx, driver, at, 6.9, 3.9); err != nil {
			t.Fatalf("location %s: %v", status, err)
		}
		var payload []byte
		if err := tx.QueryRow(ctx, `SELECT data FROM user_events WHERE recipient_id=$1::UUID AND type=$2 ORDER BY id DESC LIMIT 1`, rider, contracts.DriverEventLocationUpdated).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(payload), trip+":1") || !strings.Contains(string(payload), "capturedAt") {
			t.Fatalf("unscoped location: %s", payload)
		}
	}
	// A started trip exposes destination arrival independently of amendment quotes.
	etaRouter := &destinationETARouter{}
	api.router = etaRouter
	etaResponse := call("/rider/trips/active", rider, api.activeTrip, "")
	var etaPayload struct {
		Data struct {
			Trip struct {
				DestinationETA riderDestinationETA `json:"destinationEta"`
			} `json:"trip"`
		} `json:"data"`
	}
	if json.Unmarshal(etaResponse.Body.Bytes(), &etaPayload) != nil || etaResponse.Code != 200 || etaPayload.Data.Trip.DestinationETA.Status != "estimated" || etaPayload.Data.Trip.DestinationETA.EstimatedArrivalAt == nil {
		t.Fatalf("active destination ETA: %s", etaResponse.Body.String())
	}
	etaCalls := len(etaRouter.points)
	if foreign := call("/rider/trips/"+trip, other, api.tripDetail, trip); foreign.Code != 404 || len(etaRouter.points) != etaCalls {
		t.Fatal("foreign trip triggered ETA lookup", foreign.Body.String())
	}
	exec(`UPDATE driver_live_locations SET recorded_at=NOW()-INTERVAL '3 minutes' WHERE driver_id=$1::uuid`, driver)
	staleETA := call("/rider/trips/"+trip, rider, api.tripDetail, trip)
	var detailETAPayload struct {
		Data struct {
			DestinationETA riderDestinationETA `json:"destinationEta"`
		} `json:"data"`
	}
	if json.Unmarshal(staleETA.Body.Bytes(), &detailETAPayload) != nil || staleETA.Code != 200 || detailETAPayload.Data.DestinationETA.Status != "unavailable" || len(etaRouter.points) != etaCalls {
		t.Fatalf("stale GPS ETA: %s", staleETA.Body.String())
	}
	exec(`UPDATE driver_live_locations SET recorded_at=NOW() WHERE driver_id=$1::uuid`, driver)
	api.router = nil
	var before, after int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM user_events WHERE recipient_id=$1::UUID`, rider).Scan(&before); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE driver_assignments SET status='cancelled' WHERE trip_id=$1::UUID`, trip)
	if err := appendRiderLocation(ctx, tx, driver, time.Now(), 6.9, 3.9); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM user_events WHERE recipient_id=$1::UUID`, rider).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("former assignment forwarded location")
	}

	// One GPS capture must reach each accepted job through its own scoped event.
	extraFare, extraTrip := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route)VALUES($1::uuid,$2::uuid,'sedan',100000,'{}')`, extraFare, other)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,assigned_driver_id,status)VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'accepted')`, extraTrip, other, extraFare, driver)
	exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams)VALUES($1::uuid,'small',1000)`, extraTrip)
	exec(`INSERT INTO driver_assignments(trip_id,driver_id,attempt,status,expires_at,responded_at,trip_payload)VALUES($1::uuid,$2::uuid,1,'accepted',now()+INTERVAL '1 hour',now(),'{}')`, extraTrip, driver)
	exec(`UPDATE driver_assignments SET status='accepted' WHERE trip_id=$1::uuid`, trip)
	at := time.Now().UTC()
	if err := appendRiderLocation(ctx, tx, driver, at, 6.9, 3.9); err != nil {
		t.Fatal(err)
	}
	for owner, want := range map[string]string{rider: trip, other: extraTrip} {
		var data []byte
		if err := tx.QueryRow(ctx, `SELECT data FROM user_events WHERE recipient_id=$1::uuid AND type=$2 ORDER BY id DESC LIMIT 1`, owner, contracts.DriverEventLocationUpdated).Scan(&data); err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if json.Unmarshal(data, &payload) != nil || payload["tripId"] != want {
			t.Fatalf("cross-job GPS disclosure: %s", data)
		}
	}
	exec(`UPDATE driver_assignments SET status='cancelled' WHERE trip_id=$1::uuid`, trip)
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM user_events WHERE recipient_id=$1::uuid`, rider).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := appendRiderLocation(ctx, tx, driver, at.Add(time.Millisecond), 6.9, 3.9); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM user_events WHERE recipient_id=$1::uuid`, rider).Scan(&after); err != nil || before != after {
		t.Fatal("cancelled job retained GPS access", err)
	}
	var appended int64
	hooked := &riderHandoffDB{riderHomeDB: tx, beforeSnapshot: func() {
		event, err := messaging.AppendEventTx(ctx, tx, rider, "handoff-test", "trip.event.started", json.RawMessage(`{"tripId":"`+trip+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Sscanf(event.ID, "evt_%d", &appended); err != nil {
			t.Fatal(err)
		}
	}}
	api.pool = hooked
	handoff := call("/rider/trips/active", rider, api.activeTrip, "")
	api.pool = tx
	var response struct {
		Data struct {
			AfterEventID string `json:"afterEventId"`
		}
	}
	if err := json.Unmarshal(handoff.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	var baseline int64
	if _, err := fmt.Sscanf(response.Data.AfterEventID, "evt_%d", &baseline); err != nil {
		t.Fatal(err)
	}
	if baseline >= appended {
		t.Fatal("event between snapshot and subscription was skipped")
	}
	if rec := call("/rider/trips/"+trip, other, api.tripDetail, trip); rec.Code != 404 {
		t.Fatal("another Rider can read trip")
	}
	if rec := call("/rider/trips/"+trip, rider, api.tripDetail, trip); rec.Code != 200 || strings.Contains(rec.Body.String(), "earningsKobo") {
		t.Fatal("owned snapshot unavailable or leaks earnings")
	}
	exec(`UPDATE trips SET status='completed' WHERE id=$1::UUID`, trip)
	exec(`UPDATE driver_assignments SET status='completed' WHERE trip_id=$1::UUID`, trip)
	exec(`UPDATE driver_vehicles SET model='Changed after trip' WHERE driver_id=$1::UUID`, driver)
	completed := call("/rider/trips/"+trip, rider, api.tripDetail, trip)
	var completedPayload struct {
		Data struct {
			Assignment struct {
				Status  string `json:"status"`
				Vehicle struct {
					Make  string `json:"make"`
					Model string `json:"model"`
				} `json:"vehicle"`
			} `json:"assignment"`
		} `json:"data"`
	}
	if json.Unmarshal(completed.Body.Bytes(), &completedPayload) != nil || completed.Code != 200 || completedPayload.Data.Assignment.Status != "completed" || completedPayload.Data.Assignment.Vehicle.Make != "Audi" || completedPayload.Data.Assignment.Vehicle.Model != "A4" {
		t.Fatalf("completed trip must retain its accepted vehicle, not the current fleet: %s", completed.Body.String())
	}
	exec(`INSERT INTO trip_ratings(trip_id,actor_id,subject_id,rating) VALUES($1::uuid,$2::uuid,$3::uuid,4)`, trip, rider, driver)
	if rec := call("/rider/trips/"+trip, rider, api.tripDetail, trip); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ratingAverage": 4`) && !strings.Contains(rec.Body.String(), `"ratingAverage":4`) || !strings.Contains(rec.Body.String(), `driver_registration`) {
		t.Fatalf("public driver summary missing: %s", rec.Body.String())
	}
	exec(`INSERT INTO trip_settlements(trip_id,driver_id,rider_id,expected_amount_kobo,status) VALUES($1::UUID,$2::UUID,$3::UUID,10000,'pending')`, trip, driver, rider)
	if rec := call("/rider/trips/active", rider, api.activeTrip, ""); !strings.Contains(rec.Body.String(), `"trip":null`) {
		t.Fatal("pending settlement must not block a new ride")
	}
	exec(`UPDATE trip_settlements SET status='confirmed',resolved_at=NOW() WHERE trip_id=$1::UUID`, trip)
	if rec := call("/rider/trips/active", rider, api.activeTrip, ""); !strings.Contains(rec.Body.String(), `"trip":null`) {
		t.Fatal("settled trip still active")
	}
	count := func(want int) {
		t.Helper()
		rec := call("/rider/availability?latitude=6.9&longitude=3.9&packageSlug=sedan", rider, api.availability, "")
		var body struct {
			Data struct {
				Count int `json:"count"`
			}
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 200 || body.Data.Count != want {
			t.Fatalf("availability want=%d status=%d body=%s", want, rec.Code, rec.Body.String())
		}
	}
	exec(`UPDATE driver_vehicles SET review_status='approved',approval_status='approved',approved_at=NOW()+INTERVAL '1 second' WHERE driver_id=$1::uuid`, driver)
	count(1)
	exec(`UPDATE ride_fares SET pricing_market_code=$2 WHERE id=$1::uuid`, fare, market)
	router := &riderETATestRouter{}
	if eta := previewPickupETA(ctx, tx, router, fare, rider); eta.Seconds == nil || *eta.Seconds != 120 || router.calls != 1 {
		t.Fatalf("preview ETA: %+v calls=%d", eta, router.calls)
	}
	if eta := previewPickupETA(ctx, tx, router, fare, other); eta.Seconds != nil {
		t.Fatal("foreign fare disclosed availability")
	}
	exec(`UPDATE driver_live_locations SET recorded_at=NOW()-INTERVAL '3 minutes' WHERE driver_id=$1::uuid`, driver)
	if eta := previewPickupETA(ctx, tx, router, fare, rider); eta.Seconds != nil {
		t.Fatal("stale driver yielded preview ETA")
	}
	exec(`UPDATE driver_live_locations SET recorded_at=NOW() WHERE driver_id=$1::uuid`, driver)
	assigned := &riderTripSnapshot{ID: trip, Status: "accepted", Assignment: json.RawMessage(`{"attempt":1}`)}
	enrichAssignedPickupETA(ctx, tx, router, assigned)
	if !strings.Contains(string(assigned.Assignment), `"pickupEtaSeconds":120`) {
		t.Fatalf("assignment ETA: %s", assigned.Assignment)
	}
	assigned.Status = "arrived"
	enrichAssignedPickupETA(ctx, tx, router, assigned)
	if !strings.Contains(string(assigned.Assignment), `"pickupEtaSeconds":0`) {
		t.Fatalf("arrival ETA: %s", assigned.Assignment)
	}
	for _, change := range []struct{ name, exclude, restore string }{
		{"balance", `UPDATE driver_operating_accounts SET balance_kobo=0 WHERE driver_id=$1::UUID`, `UPDATE driver_operating_accounts SET balance_kobo=1 WHERE driver_id=$1::UUID`},
		{"presence", `UPDATE driver_socket_sessions SET expires_at=NOW()-INTERVAL '1 minute' WHERE driver_id=$1::UUID`, `UPDATE driver_socket_sessions SET expires_at=NOW()+INTERVAL '1 hour' WHERE driver_id=$1::UUID`},
		{"freshness", `UPDATE driver_live_locations SET recorded_at=NOW()-INTERVAL '31 minutes' WHERE driver_id=$1::UUID`, `UPDATE driver_live_locations SET recorded_at=NOW() WHERE driver_id=$1::UUID`},
		{"package", `UPDATE driver_vehicles SET package_slug='suv' WHERE driver_id=$1::UUID`, `UPDATE driver_vehicles SET package_slug='sedan' WHERE driver_id=$1::UUID`},
		{"eligibility", `UPDATE users SET active=FALSE WHERE id=$1::UUID`, `UPDATE users SET active=TRUE WHERE id=$1::UUID`},
		{"available", `UPDATE drivers SET available=FALSE WHERE id=$1::UUID`, `UPDATE drivers SET available=TRUE WHERE id=$1::UUID`},
		{"online", `UPDATE drivers SET online_requested=FALSE WHERE id=$1::UUID`, `UPDATE drivers SET online_requested=TRUE WHERE id=$1::UUID`},
		{"market", `UPDATE drivers SET online_market_code='OTHER' WHERE id=$1::UUID`, `UPDATE drivers SET online_market_code='` + market + `' WHERE id=$1::UUID`},
		{"radius", `UPDATE drivers SET location=ST_SetSRID(ST_MakePoint(3.8,6.8),4326)::geography WHERE id=$1::UUID`, `UPDATE drivers SET location=ST_SetSRID(ST_MakePoint(3.9,6.9),4326)::geography WHERE id=$1::UUID`},
	} {
		t.Run(change.name, func(t *testing.T) {
			exec(change.exclude, driver)
			count(0)
			if eta := previewPickupETA(ctx, tx, router, fare, rider); eta.Seconds != nil {
				t.Fatalf("ineligible driver included in ETA (%s)", change.name)
			}
			exec(change.restore, driver)
			count(1)
		})
	}
	for _, path := range []string{"/rider/availability?latitude=NaN&longitude=3.9&packageSlug=sedan", "/rider/availability?latitude=6.9&longitude=3.9&packageSlug=unknown"} {
		if rec := call(path, rider, api.availability, ""); rec.Code != 400 {
			t.Fatalf("invalid query status=%d", rec.Code)
		}
	}
	if rec := call("/rider/availability?latitude=0&longitude=0&packageSlug=sedan", rider, api.availability, ""); rec.Code != 409 {
		t.Fatal("outside market should be unavailable")
	}
	for _, item := range []struct {
		actor any
		want  string
	}{{rider, "rider"}, {driver, "driver"}, {nil, "system"}} {
		exec(`UPDATE trips SET status='cancelled',cancellation_actor_id=$2::uuid WHERE id=$1::uuid`, trip, item.actor)
		rec := call("/rider/trips/"+trip, rider, api.tripDetail, trip)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"cancellationActor":"`+item.want+`"`) {
			t.Fatalf("cancellation actor %s: %s", item.want, rec.Body.String())
		}
	}
}

type riderHandoffDB struct {
	riderHomeDB
	beforeSnapshot func()
}

type riderETATestRouter struct{ calls int }

func (r *riderETATestRouter) Route(context.Context, geo.Coordinate, geo.Coordinate) (*geo.RouteResponse, error) {
	r.calls++
	return &geo.RouteResponse{Provider: "test", Routes: []geo.Route{{Duration: 120}}}, nil
}

func (d *riderHandoffDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "SELECT t.booking_reference,t.id::TEXT") && d.beforeSnapshot != nil {
		hook := d.beforeSnapshot
		d.beforeSnapshot = nil
		hook()
	}
	return d.riderHomeDB.QueryRow(ctx, sql, args...)
}
