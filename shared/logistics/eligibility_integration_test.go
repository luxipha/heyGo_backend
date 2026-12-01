package logistics_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
)

func TestDeliveryEligibilityAndExistingMatchingPredicate(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	owner, rider, admin, approver, fare, trip, geofence := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	market := "LOGISTICS_" + uuid.NewString()
	for _, id := range []string{admin, approver} {
		exec(`INSERT INTO admin_users(id,username,password_hash) VALUES($1::uuid,$1,'test')`, id)
	}
	for _, id := range []string{owner, rider} {
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::uuid,$1,$1,ARRAY['rider','driver'])`, id)
	}
	exec(`UPDATE users SET phone_verified_at=NOW(),phone_e164='+2348098765432' WHERE id=$1::uuid`, owner)
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status) VALUES($1::uuid,'approved')`, owner)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes) VALUES($1::uuid,'bicycle','packages','box',10000,2,ARRAY['small','medium'])`, owner)
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::uuid,$2::uuid,'sedan',650000,'{}')`, fare, rider)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,status,market_code) VALUES($1::uuid,$2::uuid,$3::uuid,'pending',$4)`, trip, rider, fare, market)
	exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams) VALUES($1::uuid,'small',5000)`, trip)
	check := func(want bool) {
		t.Helper()
		var got bool
		if err := tx.QueryRow(ctx, `SELECT logistics_trip_candidate($1::uuid,$2::uuid)`, owner, trip).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("delivery candidate=%v want %v", got, want)
		}
	}
	check(false) // No configured policy or reviewed declaration.
	var policy int64
	if err = tx.QueryRow(ctx, `INSERT INTO logistics_requirement_policies(market_code,wheel_type,purpose,enabled) VALUES($1,'bicycle','packages',true) RETURNING version`, market).Scan(&policy); err != nil {
		t.Fatal(err)
	}
	check(false)
	exec(`INSERT INTO logistics_partner_reviews(driver_id,policy_version,profile_version,status,reviewed_by,reason) VALUES($1::uuid,$2,1,'approved',$3::uuid,'Synthetic reviewed declaration')`, owner, policy, admin)
	check(true)
	exec(`UPDATE logistics_trip_requirements SET weight_grams=10001 WHERE trip_id=$1::uuid`, trip)
	check(false)
	exec(`UPDATE logistics_trip_requirements SET weight_grams=5000,size='large' WHERE trip_id=$1::uuid`, trip)
	check(false)
	exec(`UPDATE logistics_trip_requirements SET size='small',package_slots=3 WHERE trip_id=$1::uuid`, trip)
	check(false)
	exec(`UPDATE logistics_trip_requirements SET package_slots=1 WHERE trip_id=$1::uuid`, trip)
	check(true)
	exec(`UPDATE logistics_partner_profiles SET version=2 WHERE driver_id=$1::uuid`, owner)
	check(false)
	exec(`UPDATE logistics_partner_profiles SET version=1 WHERE driver_id=$1::uuid`, owner)
	exec(`UPDATE users SET active=false WHERE id=$1::uuid`, owner)
	check(false)
	exec(`UPDATE users SET active=true WHERE id=$1::uuid`, owner)
	exec(`UPDATE driver_profiles SET manual_verification_status='pending' WHERE driver_id=$1::uuid`, owner)
	check(false)
	exec(`UPDATE driver_profiles SET manual_verification_status='approved' WHERE driver_id=$1::uuid`, owner)
	// Existing dispatch geographic/connection gates still apply after approval.
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at) VALUES($1::uuid,'market',$2,$2,1,ST_GeomFromText('MULTIPOLYGON(((120 10,121 10,121 11,120 11,120 10)))',4326),'approved',NOW()-INTERVAL '1 day',$3::uuid,$4::uuid,NOW())`, geofence, market, admin, approver)
	exec(`INSERT INTO operating_balance_policies(id,market_code,version,minimum_kobo,warning_kobo,allow_negative,maximum_negative_kobo,status,effective_from,created_by,approved_by,approved_at) VALUES($1::uuid,$2,1,0,0,false,0,'approved',NOW()-INTERVAL '1 day',$3::uuid,$4::uuid,NOW())`, uuid.NewString(), market, admin, approver)
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status,available,online_requested,location,online_market_code) VALUES($1::uuid,'Synthetic partner','TEST','sedan','available',true,true,ST_SetSRID(ST_MakePoint(120.5,10.5),4326)::geography,$2)`, owner, market)
	exec(`INSERT INTO driver_live_locations(driver_id,location) VALUES($1::uuid,ST_SetSRID(ST_MakePoint(120.5,10.5),4326)::geography)`, owner)
	exec(`INSERT INTO driver_socket_sessions(driver_id,session_id,expires_at) VALUES($1::uuid,$2::uuid,NOW()+INTERVAL '1 hour')`, owner, uuid.NewString())
	predicate := driverstate.AvailabilityPredicateForTrip("t.market_code", "'sedan'", "ST_SetSRID(ST_MakePoint(120.5,10.5),4326)::geography", "15000", "t.id")
	matched := func(want bool) {
		t.Helper()
		var got bool
		q := fmt.Sprintf(`SELECT COALESCE((%s),FALSE) FROM drivers d JOIN driver_eligibility e ON e.driver_id=d.id JOIN driver_live_locations l ON l.driver_id=d.id JOIN trips t ON t.id=$2::uuid WHERE d.id=$1::uuid`, predicate)
		if err := tx.QueryRow(ctx, q, owner, trip).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("existing matching predicate=%v want %v", got, want)
		}
	}
	matched(true)
	exec(`UPDATE driver_live_locations SET recorded_at=NOW()-INTERVAL '31 minutes' WHERE driver_id=$1::uuid`, owner)
	matched(false)
	exec(`UPDATE driver_live_locations SET recorded_at=NOW() WHERE driver_id=$1::uuid`, owner)
	exec(`UPDATE drivers SET online_market_code='OTHER' WHERE id=$1::uuid`, owner)
	matched(false)
	exec(`UPDATE drivers SET online_market_code=$2 WHERE id=$1::uuid`, owner, market)
	exec(`UPDATE drivers SET status='on_trip',available=false WHERE id=$1::uuid`, owner)
	matched(false)
	exec(`UPDATE drivers SET status='available',available=true WHERE id=$1::uuid`, owner)
	matched(true)
	// Passenger trips never inherit delivery approval.
	exec(`DELETE FROM logistics_trip_requirements WHERE trip_id=$1::uuid`, trip)
	matched(false)
	exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams) VALUES($1::uuid,'small',5000)`, trip)
	// New required documents invalidate the old policy review and require evidence.
	var next int64
	if err = tx.QueryRow(ctx, `INSERT INTO logistics_requirement_policies(market_code,wheel_type,purpose,enabled,required_documents) VALUES($1,'bicycle','packages',true,ARRAY['lasrra_lag_id']) RETURNING version`, market).Scan(&next); err != nil {
		t.Fatal(err)
	}
	check(false)
	exec(`INSERT INTO logistics_partner_reviews(driver_id,policy_version,profile_version,status,reviewed_by,reason) VALUES($1::uuid,$2,1,'approved',$3::uuid,'Synthetic review')`, owner, next, admin)
	check(false)
	exec(`INSERT INTO driver_documents_records(id,driver_id,type,status,storage_key,expires_at) VALUES($1::uuid,$2::uuid,'lasrra_lag_id','approved','synthetic',NOW()+INTERVAL '1 day')`, uuid.NewString(), owner)
	check(true)
	exec(`UPDATE driver_documents_records SET expires_at=NOW()-INTERVAL '1 second' WHERE driver_id=$1::uuid`, owner)
	check(false)
	exec(`INSERT INTO logistics_requirement_policies(market_code,wheel_type,purpose,enabled) VALUES($1,'bicycle','packages',false)`, market)
	check(false)
	// A previously passenger-approved car becomes packages-only without rewriting
	// its passenger approval record, and must disappear from scheduled ride offers.
	car, carFare, booking := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles,phone_verified_at,phone_e164) VALUES($1::uuid,$1,$1,ARRAY['driver'],NOW(),'+2348098765433')`, car)
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status,admin_status,admin_reviewed_at) VALUES($1::uuid,'approved','approved',NOW()+INTERVAL '1 second')`, car)
	exec(`INSERT INTO driver_vehicles(driver_id,package_slug,make,model,plate,review_status,approval_status,approved_at) VALUES($1::uuid,'sedan','Toyota','Corolla','TEST-CAR','approved','approved',NOW()+INTERVAL '1 second')`, car)
	for _, kind := range []string{"driver_license", "vehicle_license", "auto_insurance"} {
		exec(`INSERT INTO driver_documents(id,driver_id,type,status,storage_key,expires_at) VALUES($1::uuid,$2::uuid,$3,'approved','synthetic',NOW()+INTERVAL '1 day')`, uuid.NewString(), car, kind)
	}
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status,available,online_requested,online_market_code) VALUES($1::uuid,'Synthetic car','TEST-CAR','sedan','available',true,true,$2)`, car, market)
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::uuid,$2::uuid,'sedan',650000,'{}')`, carFare, rider)
	exec(`INSERT INTO scheduled_rides(id,rider_id,request_id,fare_id,policy_version,pickup_at,dispatch_at,readiness_at,ends_at,market_code,origin_region_code,destination_region_code,free_cancellation_until,pickup_window_end) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,(SELECT MIN(version) FROM scheduled_ride_policies),NOW()+INTERVAL '1 day',NOW()+INTERVAL '23 hours 30 minutes',NOW()+INTERVAL '23 hours 15 minutes',NOW()+INTERVAL '26 hours',$5,$5,$5,NOW()+INTERVAL '23 hours',NOW()+INTERVAL '24 hours 5 minutes')`, booking, rider, uuid.NewString(), carFare, market)
	passenger := func(want bool) {
		t.Helper()
		var approval, passenger, scheduled bool
		if err := tx.QueryRow(ctx, `SELECT eligible_to_drive,driver_passenger_eligible($1::uuid),scheduled_offer_eligible($1::uuid,$2::uuid) FROM driver_eligibility WHERE driver_id=$1::uuid`, car, booking).Scan(&approval, &passenger, &scheduled); err != nil {
			t.Fatal(err)
		}
		if !approval || passenger != want || scheduled != want {
			t.Fatalf("passenger isolation approval=%v passenger=%v scheduled=%v want=%v", approval, passenger, scheduled, want)
		}
	}
	passenger(true)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes) VALUES($1::uuid,'car','packages','boot',10000,2,ARRAY['small'])`, car)
	passenger(false)
	exec(`UPDATE logistics_partner_profiles SET purpose='rides',carrier='',max_weight_grams=0,package_slots=0,sizes='{}'::text[],version=2 WHERE driver_id=$1::uuid`, car)
	passenger(true)

}
