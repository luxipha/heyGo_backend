package repo

import (
	"context"
	"errors"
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
	// The normal approval (migration 166): an approved, inspected bicycle and an
	// approved application.
	exec(`WITH v AS (INSERT INTO driver_vehicle_records(id,driver_id,make,model,plate,is_active,review_status,approval_status,approved_at) VALUES(gen_random_uuid(),$1::uuid,'Test','Bicycle','',true,'approved','approved',NOW()+INTERVAL '1 hour') RETURNING id,inspection_revision)
 INSERT INTO driver_inspections_records(id,driver_id,vehicle_id,status,vehicle_revision) SELECT gen_random_uuid(),$1::uuid,id,'completed',inspection_revision FROM v`, owner)
	exec(`UPDATE driver_profiles SET admin_status='approved',updated_at=NOW(),admin_reviewed_at=NOW() WHERE driver_id=$1::uuid`, owner)
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::uuid,$2::uuid,'sedan',650000,'{}')`, fare, rider)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,status,market_code) VALUES($1::uuid,$2::uuid,$3::uuid,'assigned',$4)`, trip, rider, fare, market)
	exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams) VALUES($1::uuid,'small',5000)`, trip)
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status,available,online_requested) VALUES($1::uuid,'Synthetic partner','TEST','sedan','offered',false,true)`, owner)
	exec(`INSERT INTO driver_assignments(trip_id,driver_id,attempt,status,expires_at,trip_payload) VALUES($1::uuid,$2::uuid,1,'offered',NOW()+INTERVAL '1 minute','{}')`, trip, owner)
	var ready bool
	if err = pool.QueryRow(ctx, `SELECT logistics_trip_candidate($1::uuid,$2::uuid)`, owner, trip).Scan(&ready); err != nil || !ready {
		t.Fatalf("initial candidate %v %v", ready, err)
	}

	exec(`UPDATE driver_profiles SET suspended=TRUE WHERE driver_id=$1::uuid`, owner)
	if _, e := NewPostgresRepository(pool).UpdateWithDriver(ctx, trip, &pb.TripDriver{Id: owner}); !errors.Is(e, ErrOfferNotActive) {
		t.Fatalf("queued offer accepted during suspension: %v", e)
	}
	exec(`UPDATE driver_profiles SET suspended=FALSE WHERE driver_id=$1::uuid`, owner)
	// The partner narrows what they carry after the offer: the package no longer fits.
	exec(`UPDATE logistics_partner_profiles SET version=2,sizes=ARRAY['envelope'] WHERE driver_id=$1::uuid`, owner)
	if _, err = NewPostgresRepository(pool).UpdateWithDriver(ctx, trip, &pb.TripDriver{Id: owner}); err == nil {
		t.Fatal("accepted a profile changed after the offer")
	}
	var status string
	if err = pool.QueryRow(ctx, `SELECT status FROM trips WHERE id=$1::uuid`, trip).Scan(&status); err != nil || status != "assigned" {
		t.Fatalf("rejected acceptance changed trip: %s %v", status, err)
	}
}
