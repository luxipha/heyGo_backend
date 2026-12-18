package handler

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
)

// One verification for every partner (migration 166): the checklist follows
// the vehicle type, delivery readiness follows the normal approval, and a car
// partner's packages are ticked separately by staff.
func TestDispatchPartnerVerification(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	staff := uuid.NewString()
	exec(`INSERT INTO admin_users(id,username,password_hash) VALUES($1::uuid,$1,'test')`, staff)
	phone := time.Now().UnixNano() % 10000000
	newPartner := func() string {
		t.Helper()
		id := uuid.NewString()
		phone++
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles,phone_e164,phone_verified_at) VALUES($1::uuid,$1,$1,ARRAY['driver'],$2,NOW())`, id, fmt.Sprintf("+23484%07d", phone%10000000))
		exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status) VALUES($1::uuid,'approved')`, id)
		return id
	}
	saveChoice := func(id, body string, want int) {
		t.Helper()
		router := gin.New()
		auth := gatewayauth.NewMiddleware(contractTestVerifier{}, safetyContactTestUsers{id: id})
		registerDriverRoutes(router.Group("/", auth.Authenticate), pool, nil)
		req := httptest.NewRequest("PUT", "/driver/logistics-profile", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("save choice %s: %d want %d: %s", body, w.Code, want, w.Body.String())
		}
	}
	// approve records an approved, inspected vehicle, the listed approved
	// papers, and an approved application.
	approve := func(id, plate string, papers ...string) {
		t.Helper()
		exec(`WITH v AS (INSERT INTO driver_vehicle_records(id,driver_id,make,model,plate,package_slug,is_active,review_status,approval_status,approved_at) VALUES(gen_random_uuid(),$1::uuid,'Test','Vehicle',$2,'',true,'approved','approved',NOW()+INTERVAL '1 hour') RETURNING id,inspection_revision)
 INSERT INTO driver_inspections_records(id,driver_id,vehicle_id,status,vehicle_revision) SELECT gen_random_uuid(),$1::uuid,id,'completed',inspection_revision FROM v`, id, plate)
		for _, kind := range papers {
			exec(`INSERT INTO driver_documents_records(id,driver_id,type,status,storage_key,vehicle_id) SELECT gen_random_uuid(),$1::uuid,$2,'approved','synthetic/'||$2,CASE WHEN $2='driver_license' THEN NULL ELSE v.id END FROM driver_vehicle_records v WHERE v.driver_id=$1::uuid AND v.is_active`, id, kind)
		}
		exec(`UPDATE driver_profiles SET admin_status='approved',updated_at=NOW(),admin_reviewed_at=NOW() WHERE driver_id=$1::uuid`, id)
	}
	read := func(id string) driverstate.Eligibility {
		t.Helper()
		state, e := driverstate.Read(ctx, pool, id)
		if e != nil {
			t.Fatal(e)
		}
		return state
	}
	checklist := func(state driverstate.Eligibility) []string {
		items := []string{}
		for _, r := range state.Requirements {
			items = append(items, r.Type+":"+r.Mode)
		}
		return items
	}
	delivery := func(id string) bool {
		t.Helper()
		var ok bool
		if e := pool.QueryRow(ctx, `SELECT driver_delivery_approved($1::uuid)`, id).Scan(&ok); e != nil {
			t.Fatal(e)
		}
		return ok
	}
	a := &adminAPI{pool: pool}
	tick := func(id, body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/admin/drivers/"+id+"/packages-review", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "driverID", Value: id}}
		c.Set("admin", adminIdentity{ID: staff, Username: "test", Role: "super_admin"})
		a.reviewPackages(c)
		if w.Code != want {
			t.Fatalf("packages review %s: %d want %d: %s", body, w.Code, want, w.Body.String())
		}
	}
	packages := func(id string) (status, reason string) {
		t.Helper()
		if e := pool.QueryRow(ctx, `SELECT packages_status,packages_reason FROM driver_profiles WHERE driver_id=$1::uuid`, id).Scan(&status, &reason); e != nil {
			t.Fatal(e)
		}
		return
	}
	const bicycleChoice = `{"wheelType":"bicycle","purpose":"packages","carrier":"box","maxWeightGrams":5000,"packageSlots":1,"sizes":["small"],"version":%d}`
	const motorcycleChoice = `{"wheelType":"motorcycle","purpose":"packages","carrier":"box","maxWeightGrams":10000,"packageSlots":1,"sizes":["small"],"version":%d}`
	const carChoice = `{"wheelType":"car","purpose":%q,"carrier":"boot","maxWeightGrams":20000,"packageSlots":2,"sizes":["small"],"version":%d}`
	const carRides = `{"wheelType":"car","purpose":"rides","carrier":"","maxWeightGrams":0,"packageSlots":0,"sizes":[],"version":%d}`

	// Checklists follow the starting settings for each vehicle type.
	bike := newPartner()
	saveChoice(bike, fmt.Sprintf(bicycleChoice, 0), 200)
	if state := read(bike); state.VehicleType != "bicycle" || !slices.Equal(checklist(state), []string{"manual_identity:required", "vehicle_inspection:required"}) {
		t.Fatalf("bicycle checklist: %s %v", state.VehicleType, checklist(state))
	}
	moto := newPartner()
	saveChoice(moto, fmt.Sprintf(motorcycleChoice, 0), 200)
	if state := read(moto); state.VehicleType != "motorcycle" || !slices.Equal(checklist(state), []string{"manual_identity:required", "driver_license:required", "vehicle_license:required", "roadworthiness:optional", "auto_insurance:required", "vehicle_inspection:required"}) {
		t.Fatalf("motorcycle checklist: %s %v", state.VehicleType, checklist(state))
	}
	if status, _ := packages(bike); status != "none" {
		t.Fatalf("two-wheel partner has a packages tick: %s", status)
	}

	// An approved bicycle delivers, but is never a passenger driver, and has no
	// packages tick to set.
	if delivery(bike) {
		t.Fatal("unapproved bicycle can deliver")
	}
	approve(bike, "")
	if state := read(bike); state.EligibleToDrive || !state.EligibleToDeliver || !state.EligibleToGoOnline || !delivery(bike) {
		t.Fatalf("approved bicycle: drive=%v deliver=%v online=%v", state.EligibleToDrive, state.EligibleToDeliver, state.EligibleToGoOnline)
	}
	tick(bike, `{"status":"approved"}`, 409)
	exec(`UPDATE driver_profiles SET suspended=TRUE WHERE driver_id=$1::uuid`, bike)
	if state := read(bike); state.AdminStatus != "suspended" || state.EligibleToDeliver || state.EligibleToGoOnline || delivery(bike) {
		t.Fatalf("suspension bypassed for bicycle: %+v", state)
	}
	exec(`UPDATE driver_profiles SET suspended=FALSE WHERE driver_id=$1::uuid`, bike)
	if !delivery(bike) {
		t.Fatal("reinstating changed bicycle approval")
	}

	// A motorbike needs its rider's card and papers before it can deliver.
	approve(moto, "MOTO-1", "vehicle_license", "auto_insurance")
	if delivery(moto) {
		t.Fatal("motorbike delivered without a rider's card")
	}
	exec(`INSERT INTO driver_documents_records(id,driver_id,type,status,storage_key) VALUES(gen_random_uuid(),$1::uuid,'driver_license','approved','synthetic/card')`, moto)
	exec(`UPDATE driver_profiles SET updated_at=NOW(),admin_reviewed_at=NOW() WHERE driver_id=$1::uuid`, moto)
	if !delivery(moto) {
		t.Fatal("approved motorbike cannot deliver")
	}

	// A car partner who offers packages waits for the tick; the tick never
	// disturbs the main approval.
	car := newPartner()
	saveChoice(car, fmt.Sprintf(carChoice, "rides_and_packages", 0), 200)
	if status, _ := packages(car); status != "pending" {
		t.Fatalf("car with packages: tick %s, want pending", status)
	}
	approve(car, "CAR-1", "driver_license", "vehicle_license", "auto_insurance")
	if delivery(car) {
		t.Fatal("car delivered before staff ticked packages")
	}
	tick(car, `{"status":"rejected"}`, 400)
	tick(car, `{"status":"rejected","reason":"No boot space"}`, 200)
	if status, reason := packages(car); status != "rejected" || reason != "No boot space" || delivery(car) {
		t.Fatalf("unticked: %s %q delivery=%v", status, reason, delivery(car))
	}
	var approvalCurrent bool
	if err = pool.QueryRow(ctx, `SELECT admin_status='approved' AND admin_reviewed_at>=updated_at FROM driver_profiles WHERE driver_id=$1::uuid`, car).Scan(&approvalCurrent); err != nil || !approvalCurrent {
		t.Fatalf("unticking packages disturbed the main approval: %v %v", approvalCurrent, err)
	}
	tick(car, `{"status":"approved"}`, 200)
	if !delivery(car) {
		t.Fatal("ticked car cannot deliver")
	}

	// Turning packages off clears the tick; turning it on again goes back to staff.
	saveChoice(car, fmt.Sprintf(carRides, 1), 200)
	if status, _ := packages(car); status != "none" || delivery(car) {
		t.Fatalf("rides only: tick %s delivery=%v", status, delivery(car))
	}
	saveChoice(car, fmt.Sprintf(carChoice, "rides_and_packages", 2), 200)
	if status, _ := packages(car); status != "pending" || delivery(car) {
		t.Fatalf("packages on again: tick %s delivery=%v", status, delivery(car))
	}
	// Changing packages-only to rides-and-packages keeps an existing decision.
	tick(car, `{"status":"approved"}`, 200)
	saveChoice(car, fmt.Sprintf(carChoice, "packages", 3), 200)
	if status, _ := packages(car); status != "approved" {
		t.Fatalf("staying on packages lost the tick: %s", status)
	}

	// A new vehicle type means a different checklist: back to review and offline.
	saveChoice(car, fmt.Sprintf(motorcycleChoice, 4), 200)
	var admin, vehicleReview string
	if err = pool.QueryRow(ctx, `SELECT p.admin_status,v.review_status FROM driver_profiles p JOIN driver_vehicle_records v ON v.driver_id=p.driver_id AND v.is_active WHERE p.driver_id=$1::uuid`, car).Scan(&admin, &vehicleReview); err != nil || admin != "pending" || vehicleReview != "pending" {
		t.Fatalf("vehicle type change: application %s vehicle %s %v", admin, vehicleReview, err)
	}
	if status, _ := packages(car); status != "none" || delivery(car) {
		t.Fatalf("now a motorbike: tick %s delivery=%v", status, delivery(car))
	}

	// Staff record a bicycle in the inspection drawer without a plate or a
	// catalogue model; its own safety checks and notes are kept.
	saveVehicle := func(id, body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("PUT", "/admin/drivers/"+id+"/vehicle", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Params = gin.Params{{Key: "driverID", Value: id}}
		c.Set("admin", adminIdentity{ID: staff, Username: "test", Role: "super_admin"})
		a.updateDriverVehicle(c)
		if w.Code != want {
			t.Fatalf("save vehicle %s: %d want %d: %s", body, w.Code, want, w.Body.String())
		}
	}
	cyclist := newPartner()
	saveChoice(cyclist, fmt.Sprintf(bicycleChoice, 0), 200)
	saveVehicle(cyclist, `{"make":"Raleigh","model":"Pioneer","year":2022,"color":"Blue","plate":"","categoryIds":["`+uuid.NewString()+`"],"findings":{"checks":{"tyres":"pass","brakes":"pass"}},"conditionNotes":"Good"}`, 400)
	saveVehicle(cyclist, `{"make":"Raleigh","model":"Pioneer","year":2022,"color":"Blue","plate":"","findings":{"checks":{"tyres":"pass","brakes":"pass"}},"conditionNotes":"Good condition"}`, 200)
	var notes, plate string
	if err = pool.QueryRow(ctx, `SELECT condition_notes,COALESCE(plate,'') FROM driver_vehicle_records WHERE driver_id=$1::uuid AND is_active`, cyclist).Scan(&notes, &plate); err != nil || notes != "Good condition" || plate != "" {
		t.Fatalf("bicycle vehicle: notes %q plate %q %v", notes, plate, err)
	}
	rider := newPartner()
	saveChoice(rider, fmt.Sprintf(motorcycleChoice, 0), 200)
	saveVehicle(rider, `{"make":"Bajaj","model":"Boxer","year":2022,"color":"Red","plate":"","findings":{}}`, 400)

	// The rider's six photos are in. Staff save the bike and its checks, then
	// complete the photo inspection: no partner report or override needed.
	if _, err = pool.Exec(ctx, `INSERT INTO driver_vehicle_records(driver_id) VALUES($1::uuid) ON CONFLICT DO NOTHING`, rider); err != nil {
		t.Fatal(err)
	}
	for _, angle := range []string{"front", "rear", "left", "right", "plate", "delivery_box"} {
		if _, err = pool.Exec(ctx, `INSERT INTO driver_vehicle_photos(id,driver_id,vehicle_revision,angle,storage_key,content_type,size_bytes,uploaded_by,uploader_type) VALUES(gen_random_uuid(),$1::uuid,0,$2,'test/'||$2,'image/jpeg',1000,$1::uuid,'driver')`, rider, angle); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(ctx, `INSERT INTO driver_inspections(id,driver_id,status,vehicle_revision,vehicle_snapshot,evidence_version) VALUES(gen_random_uuid(),$1::uuid,'report_received',0,'{}'::jsonb,1)`, rider); err != nil {
		t.Fatal(err)
	}
	saveVehicle(rider, `{"make":"Bajaj","model":"Boxer","year":2022,"color":"Red","plate":"KJA 482 QX","findings":{"checks":{"tyres":"pass","brakes":"pass","lights":"pass","mirrors":"pass"}},"conditionNotes":"Good"}`, 200)
	var inspection string
	var inspectionRevision, vehicleRevision int64
	if err = pool.QueryRow(ctx, `SELECT i.id::text,i.vehicle_revision,v.inspection_revision FROM driver_inspections i JOIN driver_vehicles v ON v.driver_id=i.driver_id WHERE i.driver_id=$1::uuid AND i.status='report_received' ORDER BY i.created_at DESC,i.id DESC LIMIT 1`, rider).Scan(&inspection, &inspectionRevision, &vehicleRevision); err != nil || inspectionRevision != vehicleRevision {
		t.Fatalf("photo inspection not reopened at the saved revision: %d vs %d %v", inspectionRevision, vehicleRevision, err)
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/admin/drivers/"+rider+"/inspection/"+inspection+"/review", strings.NewReader(`{"status":"completed"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "driverID", Value: rider}, {Key: "inspectionID", Value: inspection}}
	c.Set("admin", adminIdentity{ID: staff, Username: "test", Role: "super_admin"})
	a.reviewInspection(c)
	if w.Code != 200 {
		t.Fatalf("complete two-wheel photo inspection: %d %s", w.Code, w.Body.String())
	}
}
