package handler

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

func TestRiderLocationDoesNotDeadlockTerminalDriverRelease(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	p, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: url, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err = shareddb.Migrate(ctx, p); err != nil {
		t.Fatal(err)
	}
	rider, driver, trip, fare := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(q string, a ...any) {
		t.Helper()
		if _, e := p.Exec(ctx, q, a...); e != nil {
			t.Fatal(e)
		}
	}
	for _, id := range []string{rider, driver} {
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::uuid,$1,$1,ARRAY['rider','driver'])`, id)
	}
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status,available,online_requested) VALUES($1::uuid,'QA','TEST','sedan','on_trip',FALSE,FALSE)`, driver)
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::uuid,$2::uuid,'sedan',10000,'{}')`, fare, rider)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,assigned_driver_id,status) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,'started')`, trip, rider, fare, driver)
	exec(`INSERT INTO driver_assignments(trip_id,driver_id,attempt,status,expires_at,responded_at,trip_payload) VALUES($1::uuid,$2::uuid,1,'accepted',NOW()+INTERVAL '1 minute',NOW()-INTERVAL '1 minute','{}')`, trip, driver)
	defer func() {
		cleanup := context.Background()
		p.Exec(cleanup, `DELETE FROM driver_assignments WHERE trip_id=$1::uuid`, trip)
		p.Exec(cleanup, `DELETE FROM trips WHERE id=$1::uuid`, trip)
		p.Exec(cleanup, `DELETE FROM ride_fares WHERE id=$1::uuid`, fare)
		p.Exec(cleanup, `DELETE FROM drivers WHERE id=$1::uuid`, driver)
		p.Exec(cleanup, `DELETE FROM users WHERE id IN($1::uuid,$2::uuid)`, rider, driver)
	}()
	terminal, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Rollback(context.Background())
	if _, err = terminal.Exec(ctx, `SELECT id FROM trips WHERE id=$1::uuid FOR UPDATE`, trip); err != nil {
		t.Fatal(err)
	}
	gps, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gps.Rollback(context.Background())
	var pid int
	if err = gps.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- appendRiderLocationAndRefreshMarket(ctx, gps, driver, time.Now(), 6.5, 3.4) }()
	// Wait until the GPS transaction is actually blocked by the trip lock.
	for {
		var waiting bool
		if err = p.QueryRow(ctx, `SELECT cardinality(pg_blocking_pids($1))>0`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case e := <-done:
			t.Fatalf("GPS did not lock active trip: %v", e)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	// GPS must not hold the driver while waiting for the trip. Before the fix,
	// driver_release_job and the GPS trip share lock formed a deadlock cycle.
	if _, err = terminal.Exec(ctx, `SELECT driver_release_job($1::uuid,$2::uuid)`, driver, trip); err != nil {
		t.Fatal(err)
	}
	if _, err = terminal.Exec(ctx, `UPDATE trips SET status='completed' WHERE id=$1::uuid`, trip); err != nil {
		t.Fatal(err)
	}
	if err = terminal.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = gps.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var events int
	if err = p.QueryRow(ctx, `SELECT COUNT(*) FROM user_events WHERE recipient_id=$1::uuid`, rider).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatal("terminal trip received a stale location event")
	}
}
