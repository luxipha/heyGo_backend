package repo

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

// A dispatched scheduled ride goes straight to the driver who claimed it and
// checked in. Anyone else, or a claim without check-in, still gets a normal offer.
func TestScheduledDirectOnlyForCheckedInClaimer(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not configured")
	}
	ctx := context.Background()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: url, MaxConns: 1, MaxConnIdleTime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := shareddb.Migrate(ctx, pool); err != nil {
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
	rider, claimer, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for id, role := range map[string]string{rider: "rider", claimer: "driver", other: "driver"} {
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::UUID,$1,$1,ARRAY[$2])`, id, role)
	}
	fare, trip, booking := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::UUID,$2::UUID,'sedan',10000,'{}')`, fare, rider)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,status,preferred_driver_id) VALUES($1::UUID,$2::UUID,$3::UUID,'pending',$4::UUID)`, trip, rider, fare, claimer)
	exec(`INSERT INTO scheduled_rides(id,rider_id,request_id,fare_id,policy_version,pickup_at,dispatch_at,readiness_at,ends_at,market_code,origin_region_code,destination_region_code,free_cancellation_until,pickup_window_end,driver_id,trip_id)
	VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,(SELECT MIN(version) FROM scheduled_ride_policies),NOW()+INTERVAL '20 minutes',NOW(),NOW()-INTERVAL '15 minutes',NOW()+INTERVAL '2 hours','LAGOS','LAGOS','LAGOS',NOW(),NOW()+INTERVAL '25 minutes',$5::uuid,$6::uuid)`, booking, rider, uuid.NewString(), fare, claimer, trip)
	direct := func(driver string) bool {
		t.Helper()
		var ok bool
		if err := tx.QueryRow(ctx, scheduledDirectSQL, trip, driver).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if direct(claimer) {
		t.Fatal("claimer without check-in was assigned directly")
	}
	exec(`UPDATE scheduled_rides SET ready_at=NOW() WHERE id=$1::uuid`, booking)
	if !direct(claimer) {
		t.Fatal("checked-in claimer was not assigned directly")
	}
	if direct(other) {
		t.Fatal("another driver was assigned directly")
	}
}
