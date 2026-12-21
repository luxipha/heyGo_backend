package repo

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

func TestReconcileTerminalAssignmentsPreservesActiveStack(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	p, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: url, MaxConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err = shareddb.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	exec := func(q string, a ...any) {
		t.Helper()
		if _, e := tx.Exec(ctx, q, a...); e != nil {
			t.Fatal(e)
		}
	}
	rider, driver := uuid.NewString(), uuid.NewString()
	for _, id := range []string{rider, driver} {
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::uuid,$1,$1,ARRAY['rider','driver'])`, id)
	}
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status,available,online_requested) VALUES($1::uuid,'QA','TEST','sedan','on_trip',FALSE,FALSE)`, driver)
	trips := map[string]string{}
	for _, status := range []string{"cancelled", "completed", "accepted", "assigned"} {
		id, fare := uuid.NewString(), uuid.NewString()
		trips[status] = id
		exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::uuid,$2::uuid,'sedan',10000,'{}')`, fare, rider)
		exec(`INSERT INTO trips(id,rider_id,ride_fare_id,assigned_driver_id,status) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5)`, id, rider, fare, driver, status)
		assignment := "accepted"
		if status == "assigned" {
			assignment = "offered"
		}
		exec(`INSERT INTO driver_assignments(trip_id,driver_id,attempt,status,expires_at,trip_payload) VALUES($1::uuid,$2::uuid,1,$3,NOW()+INTERVAL '1 minute','{}')`, id, driver, assignment)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err = reconcileTerminalAssignments(ctx, tx, driver); err != nil {
			t.Fatal(err)
		}
		for status, trip := range trips {
			want := status
			if status == "assigned" {
				want = "offered"
			}
			var got string
			if err = tx.QueryRow(ctx, `SELECT status FROM driver_assignments WHERE trip_id=$1::uuid`, trip).Scan(&got); err != nil || got != want {
				t.Fatalf("%s: %s %v", status, got, err)
			}
		}
		var status string
		var available bool
		if err = tx.QueryRow(ctx, `SELECT status,available FROM drivers WHERE id=$1::uuid`, driver).Scan(&status, &available); err != nil || status != "on_trip" || available {
			t.Fatalf("active stack released: %s/%v %v", status, available, err)
		}
	}
	// Releasing the last live job must still preserve the pending offer.
	exec(`UPDATE trips SET status='completed' WHERE id=$1::uuid`, trips["accepted"])
	if err = reconcileTerminalAssignments(ctx, tx, driver); err != nil {
		t.Fatal(err)
	}
	var status string
	if err = tx.QueryRow(ctx, `SELECT status FROM drivers WHERE id=$1::uuid`, driver).Scan(&status); err != nil || status != "offered" {
		t.Fatalf("pending offer lost: %s %v", status, err)
	}
	exec(`UPDATE trips SET status='cancelled' WHERE id=$1::uuid`, trips["assigned"])
	if err = reconcileTerminalAssignments(ctx, tx, driver); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT status FROM drivers WHERE id=$1::uuid`, driver).Scan(&status); err != nil || status != "offline" {
		t.Fatalf("offline request ignored: %s %v", status, err)
	}
}
