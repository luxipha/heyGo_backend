package repo

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	pb "github.com/luxipha/heyGo_backend/shared/proto/trip"
)

func TestDeliveryAcceptanceRejectsChangedProfileAfterOffer(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	owner, rider, admin, fare, trip := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	market := "LOG_ACCEPT_" + uuid.NewString()
	exec(`INSERT INTO admin_users(id,username,password_hash) VALUES($1::uuid,$1,'test')`, admin)
	for _, id := range []string{owner, rider} {
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::uuid,$1,$1,ARRAY['driver','rider'])`, id)
	}
	exec(`UPDATE users SET phone_verified_at=NOW(),phone_e164=$2 WHERE id=$1::uuid`, owner, fmt.Sprintf("+23481%07d", time.Now().UnixNano()%10000000))
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status) VALUES($1::uuid,'approved')`, owner)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes) VALUES($1::uuid,'bicycle','packages','box',10000,1,ARRAY['small'])`, owner)
	var policy int64
	if err = pool.QueryRow(ctx, `INSERT INTO logistics_requirement_policies(market_code,wheel_type,purpose,enabled) VALUES($1,'bicycle','packages',true) RETURNING version`, market).Scan(&policy); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO logistics_partner_reviews(driver_id,policy_version,profile_version,status,reviewed_by,reason) VALUES($1::uuid,$2,1,'approved',$3::uuid,'Synthetic review')`, owner, policy, admin)
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::uuid,$2::uuid,'sedan',650000,'{}')`, fare, rider)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,status,market_code) VALUES($1::uuid,$2::uuid,$3::uuid,'assigned',$4)`, trip, rider, fare, market)
	exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams) VALUES($1::uuid,'small',5000)`, trip)
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status,available,online_requested) VALUES($1::uuid,'Synthetic partner','TEST','sedan','offered',false,true)`, owner)
	exec(`INSERT INTO driver_assignments(trip_id,driver_id,attempt,status,expires_at,trip_payload) VALUES($1::uuid,$2::uuid,1,'offered',NOW()+INTERVAL '1 minute','{}')`, trip, owner)
	var ready bool
	if err = pool.QueryRow(ctx, `SELECT logistics_trip_candidate($1::uuid,$2::uuid)`, owner, trip).Scan(&ready); err != nil || !ready {
		t.Fatalf("initial candidate %v %v", ready, err)
	}
	exec(`UPDATE logistics_partner_profiles SET version=2 WHERE driver_id=$1::uuid`, owner)
	if _, err = NewPostgresRepository(pool).UpdateWithDriver(ctx, trip, &pb.TripDriver{Id: owner}); err == nil {
		t.Fatal("accepted a profile changed after the offer")
	}
	var status string
	if err = pool.QueryRow(ctx, `SELECT status FROM trips WHERE id=$1::uuid`, trip).Scan(&status); err != nil || status != "assigned" {
		t.Fatalf("rejected acceptance changed trip: %s %v", status, err)
	}
}
