package delivery

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	driverrepo "github.com/luxipha/heyGo_backend/services/driver-service/repo"
	triprepo "github.com/luxipha/heyGo_backend/services/trip-service/repo"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
	tripproto "github.com/luxipha/heyGo_backend/shared/proto/trip"
)

// An accept the driver tapped inside the offer window must survive a slow
// queue: the offer is judged by the recorded tap, not by when trip-service
// receives the command. A tap never recorded, or recorded too long ago, must not.
func TestOfferAcceptJudgedByTapTime(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := f.p.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO driver_live_locations(driver_id,location)VALUES($1::uuid,ST_SetSRID(ST_MakePoint(124.5,15.5),4326)::geography)`, f.driver)
	exec(`INSERT INTO driver_socket_sessions(driver_id,session_id,expires_at)VALUES($1::uuid,$2::uuid,now()+INTERVAL '1 hour')`, f.driver, uuid.NewString())
	exec(`INSERT INTO driver_operating_accounts(driver_id,balance_kobo)VALUES($1::uuid,1000000)`, f.driver)
	drivers := driverrepo.NewPostgresDriverRepository(f.p)
	trips := triprepo.NewPostgresRepository(f.p)

	offer := func() string {
		t.Helper()
		exec(`UPDATE drivers SET available=true,status='available',online_requested=true,online_market_code=$2,location=ST_SetSRID(ST_MakePoint(124.5,15.5),4326)::geography WHERE id=$1::uuid`, f.driver, f.market)
		id := f.book(t)
		var payload []byte
		if e := f.p.QueryRow(ctx, `SELECT payload FROM trip_event_outbox WHERE trip_id=$1::uuid AND topic=$2 ORDER BY id LIMIT 1`, id, contracts.TripEventCreated).Scan(&payload); e != nil {
			t.Fatal(e)
		}
		if c, e := drivers.MatchAndReserve(ctx, id, "logistics", 15.5, 124.5, 15000, 20*time.Second, payload); e != nil || c.Driver.Id != f.driver {
			t.Fatalf("offer %+v %v", c, e)
		}
		return id
	}
	status := func(id string) string {
		t.Helper()
		var s string
		if e := f.p.QueryRow(ctx, `SELECT status FROM driver_assignments WHERE trip_id=$1::uuid AND driver_id=$2::uuid`, id, f.driver).Scan(&s); e != nil {
			t.Fatal(e)
		}
		return s
	}
	accept := func(id string) error {
		_, e := trips.UpdateWithDriver(ctx, id, &tripproto.TripDriver{Id: f.driver})
		return e
	}
	cancel := func(id string) {
		t.Helper()
		snap, e := f.s.Get(ctx, f.owner, id)
		if e != nil {
			t.Fatal(e)
		}
		if e = f.s.Act(ctx, f.owner, id, Action{RequestID: uuid.NewString(), ExpectedRevision: snap.Revision, Action: "cancel", Reason: "Test cleanup"}); e != nil {
			t.Fatal(e)
		}
	}

	// No tap recorded: the expired offer is released and a late accept fails.
	id := offer()
	exec(`UPDATE driver_assignments SET expires_at=now()-INTERVAL '1 second' WHERE trip_id=$1::uuid`, id)
	if _, e := drivers.ExpireOffers(ctx, 10); e != nil {
		t.Fatal(e)
	}
	if s := status(id); s != "timed_out" {
		t.Fatalf("untapped offer %s, want timed_out", s)
	}
	if e := accept(id); !errors.Is(e, triprepo.ErrOfferNotActive) {
		t.Fatalf("late untapped accept: %v", e)
	}
	cancel(id)

	// Tap recorded too late: the gateway records nothing once the offer expired.
	id = offer()
	exec(`UPDATE driver_assignments SET expires_at=now()-INTERVAL '1 second' WHERE trip_id=$1::uuid`, id)
	exec(driverstate.RecordAcceptSQL, id, f.driver)
	var recorded bool
	if e := f.p.QueryRow(ctx, `SELECT accept_requested_at IS NOT NULL FROM driver_assignments WHERE trip_id=$1::uuid`, id).Scan(&recorded); e != nil || recorded {
		t.Fatalf("recorded a tap after expiry: %v %v", recorded, e)
	}
	exec(`UPDATE driver_assignments SET status='timed_out' WHERE trip_id=$1::uuid`, id)
	exec(`SELECT driver_release_job($1::uuid,$2::uuid)`, f.driver, id)
	cancel(id)

	// Tap recorded but its command never arrived: released after the grace period.
	id = offer()
	exec(driverstate.RecordAcceptSQL, id, f.driver)
	exec(`UPDATE driver_assignments SET accept_requested_at=now()-INTERVAL '70 seconds',expires_at=now()-INTERVAL '65 seconds' WHERE trip_id=$1::uuid`, id)
	if _, e := drivers.ExpireOffers(ctx, 10); e != nil {
		t.Fatal(e)
	}
	if s := status(id); s != "timed_out" {
		t.Fatalf("stale tap %s, want timed_out", s)
	}
	if e := accept(id); !errors.Is(e, triprepo.ErrOfferNotActive) {
		t.Fatalf("stale tap accept: %v", e)
	}
	cancel(id)

	// Tapped in time, command delayed past the window: held, then accepted.
	id = offer()
	exec(driverstate.RecordAcceptSQL, id, f.driver)
	exec(`UPDATE driver_assignments SET accept_requested_at=now()-INTERVAL '30 seconds',expires_at=now()-INTERVAL '25 seconds' WHERE trip_id=$1::uuid`, id)
	if _, e := drivers.ExpireOffers(ctx, 10); e != nil {
		t.Fatal(e)
	}
	if s := status(id); s != "offered" {
		t.Fatalf("in-time tap %s, want offered", s)
	}
	if e := accept(id); e != nil {
		t.Fatalf("in-time tap accept: %v", e)
	}
	if s := status(id); s != "accepted" {
		t.Fatalf("accepted offer %s", s)
	}
}
