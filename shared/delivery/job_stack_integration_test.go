package delivery

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	driverrepo "github.com/luxipha/heyGo_backend/services/driver-service/repo"
	triprepo "github.com/luxipha/heyGo_backend/services/trip-service/repo"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	tripproto "github.com/luxipha/heyGo_backend/shared/proto/trip"
	"testing"
	"time"
)

func TestDeliveryJobStackKeepsOtherAssignments(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := f.p.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	approver := uuid.NewString()
	exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test')`, approver)
	exec(`INSERT INTO operating_balance_policies(id,market_code,version,minimum_kobo,warning_kobo,allow_negative,maximum_negative_kobo,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,$2,1,0,0,false,0,'approved',now()-INTERVAL '1 day',$3::uuid,$4::uuid,now()) ON CONFLICT(market_code,version) DO NOTHING`, uuid.NewString(), f.market, f.admin, approver)
	exec(`INSERT INTO driver_live_locations(driver_id,location)VALUES($1::uuid,ST_SetSRID(ST_MakePoint(124.5,15.5),4326)::geography)`, f.driver)
	exec(`INSERT INTO driver_socket_sessions(driver_id,session_id,expires_at)VALUES($1::uuid,$2::uuid,now()+INTERVAL '1 hour')`, f.driver, uuid.NewString())
	exec(`UPDATE drivers SET available=true,status='available',online_requested=true,online_market_code=$2,location=ST_SetSRID(ST_MakePoint(124.5,15.5),4326)::geography WHERE id=$1::uuid`, f.driver, f.market)
	drivers := driverrepo.NewPostgresDriverRepository(f.p)
	trips := triprepo.NewPostgresRepository(f.p)
	offer := func(id string) {
		t.Helper()
		var payload []byte
		if e := f.p.QueryRow(ctx, `SELECT payload FROM trip_event_outbox WHERE trip_id=$1::uuid AND topic=$2 ORDER BY id LIMIT 1`, id, contracts.TripEventCreated).Scan(&payload); e != nil {
			t.Fatal(e)
		}
		c, e := drivers.MatchAndReserve(ctx, id, "logistics", 15.5, 124.5, 15000, time.Minute, payload)
		if e != nil || c.Driver.Id != f.driver {
			t.Fatalf("offer %+v %v", c, e)
		}
	}
	accept := func(id string) {
		t.Helper()
		if _, e := trips.UpdateWithDriver(ctx, id, &tripproto.TripDriver{Id: f.driver}); e != nil {
			t.Fatal(e)
		}
	}
	busy := func(want bool) {
		t.Helper()
		var available bool
		var status string
		if e := f.p.QueryRow(ctx, `SELECT available,status FROM drivers WHERE id=$1::uuid`, f.driver).Scan(&available, &status); e != nil {
			t.Fatal(e)
		}
		if available == want || want && status != "on_trip" {
			t.Fatalf("busy=%v status=%s available=%v", want, status, available)
		}
	}
	first := f.book(t)
	offer(first)
	accept(first)
	second := f.book(t)
	offer(second)
	if _, e := drivers.DeclineAssignment(ctx, second, f.driver); e != nil {
		t.Fatal(e)
	}
	busy(true)
	third := f.book(t)
	offer(third)
	accept(third)
	busy(true)

	// Completing one delivery with real proof must preserve the other assignment.
	snap, e := f.s.Get(ctx, f.owner, first)
	if e != nil {
		t.Fatal(e)
	}
	if e = f.s.Act(ctx, f.driver, first, action(t, f, first, f.driver, "collect", snap.PickupCode, f.proof(t, first, "pickup"), 0)); e != nil {
		t.Fatal(e)
	}
	var secret []byte
	if e = f.p.QueryRow(ctx, `SELECT delivery_secret FROM delivery_jobs WHERE trip_id=$1::uuid`, first).Scan(&secret); e != nil {
		t.Fatal(e)
	}
	code, e := open(f.s.Key, first, "delivery", secret)
	if e != nil {
		t.Fatal(e)
	}
	if e = f.s.Act(ctx, f.driver, first, action(t, f, first, f.driver, "deliver", code, f.proof(t, first, "delivery"), 240000)); e != nil {
		t.Fatal(e)
	}
	busy(true)
	var count int
	if e = f.p.QueryRow(ctx, `SELECT count(*) FROM driver_assignments WHERE driver_id=$1::uuid AND status='accepted'`, f.driver).Scan(&count); e != nil || count != 1 {
		t.Fatalf("remaining=%d %v", count, e)
	}
	snap, e = f.s.Get(ctx, f.owner, third)
	if e != nil {
		t.Fatal(e)
	}
	if e = f.s.Act(ctx, f.owner, third, Action{RequestID: uuid.NewString(), ExpectedRevision: snap.Revision, Action: "cancel", Reason: "Cancel final job"}); e != nil {
		t.Fatal(e)
	}
	busy(false)
	// A mixed stack is controlled by the explicit passenger-sharing preference.
	passenger := uuid.NewString()
	fare := uuid.NewString()
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route)VALUES($1::uuid,$2::uuid,'sedan',100000,'{}')`, fare, f.owner)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,assigned_driver_id,status)VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'accepted')`, passenger, f.owner, fare, f.driver)
	payload, _ := json.Marshal(map[string]any{})
	exec(`INSERT INTO driver_assignments(trip_id,driver_id,attempt,status,expires_at,trip_payload)VALUES($1::uuid,$2::uuid,1,'accepted',now()+INTERVAL '1 hour',$3)`, passenger, f.driver, payload)
	candidate := f.book(t)
	var allowed bool
	if e = f.p.QueryRow(ctx, `SELECT driver_stack_allows($1::uuid,$2::uuid)`, f.driver, candidate).Scan(&allowed); e != nil || allowed {
		t.Fatalf("mixed without consent %v %v", allowed, e)
	}
	exec(`UPDATE logistics_partner_profiles SET wheel_type='car',purpose='rides_and_packages',carrier='boot',with_passengers=true WHERE driver_id=$1::uuid`, f.driver)
	if e = f.p.QueryRow(ctx, `SELECT driver_stack_allows($1::uuid,$2::uuid)`, f.driver, candidate).Scan(&allowed); e != nil || !allowed {
		t.Fatalf("mixed with consent %v %v", allowed, e)
	}

	// Dispatch and accept a delivery while an actual passenger assignment remains active.
	// The partner now drives a car offering rides and packages: the car's papers
	// and licence are approved, and staff ticked packages.
	exec(`UPDATE driver_vehicle_records SET make='Toyota',model='Corolla',plate='TEST-MIXED',package_slug='sedan' WHERE driver_id=$1::uuid AND is_active`, f.driver)
	exec(`INSERT INTO driver_documents_records(id,driver_id,type,status,storage_key,vehicle_id)SELECT gen_random_uuid(),$1::uuid,kind,'approved','synthetic/'||kind,CASE WHEN kind='driver_license' THEN NULL ELSE v.id END FROM unnest(ARRAY['driver_license','vehicle_license','auto_insurance']) kind,driver_vehicle_records v WHERE v.driver_id=$1::uuid AND v.is_active`, f.driver)
	exec(`UPDATE driver_profiles SET packages_status='approved',updated_at=now(),admin_reviewed_at=now() WHERE driver_id=$1::uuid`, f.driver)
	exec(`UPDATE drivers SET status='on_trip',available=false WHERE id=$1::uuid`, f.driver)
	offer(candidate)
	accept(candidate)
	busy(true)
	if e = f.p.QueryRow(ctx, `SELECT count(*) FROM driver_assignments WHERE driver_id=$1::uuid AND status='accepted'`, f.driver).Scan(&count); e != nil || count != 2 {
		t.Fatalf("ride plus delivery count=%d %v", count, e)
	}
	if e = f.p.QueryRow(ctx, `SELECT driver_stack_allows($1::uuid,$2::uuid)`, f.driver, uuid.NewString()).Scan(&allowed); e != nil || allowed {
		t.Fatalf("second passenger should stay blocked %v %v", allowed, e)
	}
}
