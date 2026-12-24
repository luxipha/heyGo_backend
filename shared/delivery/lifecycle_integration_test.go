package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	driverrepo "github.com/luxipha/heyGo_backend/services/driver-service/repo"
	triprepo "github.com/luxipha/heyGo_backend/services/trip-service/repo"
	"github.com/luxipha/heyGo_backend/shared/commission"
	"github.com/luxipha/heyGo_backend/shared/contracts"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"github.com/luxipha/heyGo_backend/shared/geo"
	tripproto "github.com/luxipha/heyGo_backend/shared/proto/trip"
	"github.com/luxipha/heyGo_backend/shared/statutory"
	"github.com/luxipha/heyGo_backend/shared/storage"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type testRoutes struct{}

func (testRoutes) Route(_ context.Context, a, b geo.Coordinate) (*geo.RouteResponse, error) {
	return &geo.RouteResponse{Routes: []geo.Route{{Distance: 4000, Duration: 900, Geometry: geo.Geometry{Coordinates: [][]float64{{a.Longitude, a.Latitude}, {b.Longitude, b.Latitude}}}}}}, nil
}

type memoryFiles struct {
	sync.Mutex
	data map[string][]byte
}

func (f *memoryFiles) PresignPut(_ context.Context, k, ct string, n int64, d time.Duration) (string, http.Header, error) {
	return k, nil, nil
}
func (f *memoryFiles) PresignGet(_ context.Context, k string, d time.Duration) (string, error) {
	return k, nil
}
func (f *memoryFiles) Head(_ context.Context, k string) (storage.ObjectInfo, error) {
	f.Lock()
	defer f.Unlock()
	b, ok := f.data[k]
	if !ok {
		return storage.ObjectInfo{}, fmt.Errorf("missing")
	}
	return storage.ObjectInfo{Size: int64(len(b)), ContentType: "image/png"}, nil
}
func (f *memoryFiles) Get(_ context.Context, k string) (io.ReadCloser, error) {
	f.Lock()
	defer f.Unlock()
	return io.NopCloser(bytes.NewReader(f.data[k])), nil
}
func (f *memoryFiles) Put(_ context.Context, k, ct string, r io.Reader, n int64) error {
	b, e := io.ReadAll(r)
	if e != nil {
		return e
	}
	f.Lock()
	defer f.Unlock()
	f.data[k] = b
	return nil
}
func (f *memoryFiles) Delete(_ context.Context, k string) error {
	f.Lock()
	defer f.Unlock()
	delete(f.data, k)
	return nil
}

type fixture struct {
	s                                   *Service
	p                                   *pgxpool.Pool
	owner, driver, other, admin, market string
	draft                               Draft
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	p, e := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 8})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(p.Close)
	// Serialize this fixed geographic fixture across concurrent go-test
	// processes; unrelated services use other fixture coordinates.
	fixtureConn, e := p.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = fixtureConn.Exec(ctx, `SELECT pg_advisory_lock(hashtext('heygo_delivery_fixture_local_market'))`); e != nil {
		fixtureConn.Release()
		t.Fatal(e)
	}
	t.Cleanup(func() {
		_, _ = fixtureConn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtext('heygo_delivery_fixture_local_market'))`)
		fixtureConn.Release()
	})

	if e = shareddb.Migrate(ctx, p); e != nil {
		t.Fatal(e)
	}
	f := &fixture{p: p, owner: uuid.NewString(), driver: uuid.NewString(), other: uuid.NewString(), admin: uuid.NewString(), market: "DELIVERY_" + uuid.NewString()}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e = p.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test')`, f.admin)
	for i, id := range []string{f.owner, f.driver, f.other} {
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles,phone_e164,phone_verified_at,email,email_verified)VALUES($1::uuid,$1,$1,ARRAY['rider','driver'],$2,now(),$3,true)`, id, fmt.Sprintf("+2348%09d", (time.Now().UnixNano()+int64(i))%1000000000), id+"@example.test")
		exec(`INSERT INTO rider_profiles(rider_id,display_name)VALUES($1::uuid,'Test Rider')`, id)
	}
	approver := uuid.NewString()
	exec(`INSERT INTO admin_users(id,username,password_hash)VALUES($1::uuid,$1,'test')`, approver)
	// Retire only this fixture's market after testing; immutable histories remain
	// inside the disposable DB, and repeated tests cannot create overlapping areas.
	t.Cleanup(func() {
		_, _ = p.Exec(ctx, `UPDATE trip_geofences SET effective_until=now() WHERE code=$1 AND effective_until IS NULL`, f.market)
	})
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,'market',$2,$2,1,ST_GeomFromText('MULTIPOLYGON(((124 15,125 15,125 16,124 16,124 15)))',4326),'approved',now()-INTERVAL '1 day',$3::uuid,$4::uuid,now())`, uuid.NewString(), f.market, f.admin, approver)
	for _, service := range []string{"express", "scheduled"} {
		exec(`INSERT INTO service_commission_policies(id,service,market_code,enabled,commission_bps,cancellation_before_pickup_bps,return_fare_bps,reason,created_by)VALUES($1::uuid,$2,$3,true,0,0,2500,'Synthetic no-fee legacy fixture',$4::uuid)`, uuid.NewString(), "logistics."+service, f.market, f.admin)
		exec(`INSERT INTO delivery_rate_policies(market_code,service,size,enabled,base_kobo,per_km_kobo,max_weight_grams,max_distance_meters,minimum_advance_hours,commission_bps,return_earning_bps,payment_methods,created_by,reason)VALUES($1,$2,'small',true,200000,10000,10000,100000,72,0,2500,ARRAY['cash_on_delivery','prepaid','transfer_on_delivery'],$3::uuid,'Synthetic test policy')`, f.market, service, f.admin)
	}
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status)VALUES($1::uuid,'approved')`, f.driver)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes)VALUES($1::uuid,'bicycle','packages','box',10000,1,ARRAY['small'])`, f.driver)
	approveTestPartner(t, p, f.driver)
	exec(`INSERT INTO drivers(id,name,car_plate,package_slug,status)VALUES($1::uuid,'Test partner','','','offline')`, f.driver)
	exec(`INSERT INTO operating_balance_policies(id,market_code,version,minimum_kobo,warning_kobo,allow_negative,maximum_negative_kobo,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,$2,1,0,0,false,0,'approved',now()-INTERVAL '1 day',$3::uuid,$4::uuid,now()) ON CONFLICT(market_code,version) DO NOTHING`, uuid.NewString(), f.market, f.admin, approver)
	f.s = &Service{Pool: p, Routes: testRoutes{}, Key: bytes.Repeat([]byte{17}, 32), Files: &memoryFiles{data: map[string][]byte{}}}
	f.draft = Draft{Pickup: Place{Coordinate: geo.Coordinate{Latitude: 15.5, Longitude: 124.5}, Address: "Pickup test address"}, Dropoff: Place{Coordinate: geo.Coordinate{Latitude: 15.52, Longitude: 124.52}, Address: "Dropoff test address"}, SenderName: "Sender", SenderPhone: "08031234567", RecipientName: "Recipient", RecipientPhone: "08039876543", Size: "small", WeightGrams: 1000, Contents: "Books", Permitted: true, Service: "express", PaymentMethod: "cash_on_delivery"}
	return f
}
func (f *fixture) book(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	q, e := f.s.Quote(ctx, f.owner, f.draft)
	if e != nil {
		t.Fatal(e)
	}
	if q.FareKobo != 240000 {
		t.Fatalf("fare %d", q.FareKobo)
	}
	id, e := f.s.Book(ctx, f.owner, q.ID)
	if e != nil {
		t.Fatal(e)
	}
	again, e := f.s.Book(ctx, f.owner, q.ID)
	if e != nil || again != id {
		t.Fatalf("booking retry %s %v", again, e)
	}
	return id
}
func (f *fixture) assign(t *testing.T, id string) {
	t.Helper()
	if _, e := f.p.Exec(context.Background(), `UPDATE trips SET assigned_driver_id=$2::uuid,status='accepted',version=version+1 WHERE id=$1::uuid`, id, f.driver); e != nil {
		t.Fatal(e)
	}
}
func (f *fixture) proof(t *testing.T, id, phase string) string {
	t.Helper()
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	u, e := f.s.ReserveUpload(context.Background(), f.driver, id, UploadRequest{Phase: phase, ContentType: "image/png", SizeBytes: int64(b.Len())})
	if e != nil {
		t.Fatal(e)
	}
	if e = f.s.Files.Put(context.Background(), u.URL, "image/png", bytes.NewReader(b.Bytes()), int64(b.Len())); e != nil {
		t.Fatal(e)
	}
	return u.ID
}
func action(t *testing.T, f *fixture, id, actor, name, code, upload string, amount int64) Action {
	t.Helper()
	v, e := f.s.Get(context.Background(), actor, id)
	if e != nil {
		t.Fatal(e)
	}
	return Action{RequestID: uuid.NewString(), ExpectedRevision: v.Revision, Action: name, Code: code, UploadID: upload, CollectedKobo: amount}
}
func TestDeliveryCustodyAndPrivacy(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	id := f.book(t)
	if _, e := f.s.Get(ctx, f.other, id); e == nil {
		t.Fatal("foreign read allowed")
	}
	v, e := f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	if v.PickupCode != "" {
		t.Fatal("pickup code before acceptance")
	}
	if _, e = f.s.Track(ctx, v.TrackingToken); e != nil {
		t.Fatal(e)
	}
	if len(v.TrackingToken) != 15 {
		t.Fatalf("tracking token length %d", len(v.TrackingToken))
	}
	var encryptedTracking []byte
	if e = f.p.QueryRow(ctx, `SELECT tracking_secret FROM delivery_jobs WHERE trip_id=$1::uuid`, id).Scan(&encryptedTracking); e != nil {
		t.Fatal(e)
	}
	legacy, e := open(f.s.Key, id, "tracking", encryptedTracking)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.s.Track(ctx, legacy); e != nil {
		t.Fatal("legacy tracking broke", e)
	}
	if _, e = f.s.Track(ctx, v.BookingReference); e == nil {
		t.Fatal("booking reference granted public tracking")
	}
	if _, e = f.s.Track(ctx, legacyShortTrackingToken(legacy)); e != nil {
		t.Fatal("v1 short tracking broke", e)
	}
	if _, e = f.s.Track(ctx, strings.ToLower(v.TrackingToken)); e != nil {
		t.Fatal("lowercase tracking failed", e)
	}
	grouped := v.TrackingToken[:5] + "-" + v.TrackingToken[5:10] + "-" + v.TrackingToken[10:]
	if _, e = f.s.Track(ctx, grouped); e != nil {
		t.Fatal("grouped tracking failed", e)
	}
	alias := v.TrackingToken
	if _, e = f.p.Exec(ctx, `UPDATE delivery_jobs SET readable_tracking_hash=NULL WHERE trip_id=$1::uuid`, id); e != nil {
		t.Fatal(e)
	}
	v, e = f.s.Get(ctx, f.owner, id)
	if e != nil || v.TrackingToken != alias {
		t.Fatal("alias changed on restoration", e)
	}
	if _, e = f.s.Track(ctx, alias); e != nil {
		t.Fatal("legacy booking alias not backfilled", e)
	}
	if _, e = f.s.Track(ctx, "bad"); e == nil {
		t.Fatal("invalid token")
	}
	f.assign(t, id)
	repo := triprepo.NewPostgresRepository(f.p)
	if _, _, e = repo.Start(ctx, id, f.driver); e == nil {
		t.Fatal("legacy start bypass")
	}
	if _, _, e = repo.Cancel(ctx, id, f.owner, "bypass"); e == nil {
		t.Fatal("legacy cancellation bypass")
	}
	v, e = f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	code := v.PickupCode
	if len(code) != 6 {
		t.Fatal("no pickup code")
	}
	driverView, e := f.s.Get(ctx, f.driver, id)
	if e != nil || driverView.PickupCode != "" || driverView.TrackingToken != "" {
		t.Fatal("driver secret leak")
	}
	upload := f.proof(t, id, "pickup")
	a := action(t, f, id, f.driver, "collect", "999999", upload, 0)
	if a.Code == code {
		a.Code = "000000"
	}
	if e = f.s.Act(ctx, f.driver, id, a); e == nil {
		t.Fatal("wrong code accepted")
	}
	var attempts int
	if e = f.p.QueryRow(ctx, `SELECT pickup_attempts FROM delivery_jobs WHERE trip_id=$1::uuid`, id).Scan(&attempts); e != nil || attempts != 1 {
		t.Fatalf("attempt not durable %d %v", attempts, e)
	}
	a.Code = code
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatalf("idempotent collect %v", e)
	}
	cancel := action(t, f, id, f.owner, "cancel", "", "", 0)
	if e = f.s.Act(ctx, f.owner, id, cancel); e == nil {
		t.Fatal("cancel after custody")
	}
	if _, _, e = repo.Complete(ctx, id, f.driver); e == nil {
		t.Fatal("legacy complete bypass")
	}
	var encrypted []byte
	if e = f.p.QueryRow(ctx, `SELECT delivery_secret FROM delivery_jobs WHERE trip_id=$1::uuid`, id).Scan(&encrypted); e != nil {
		t.Fatal(e)
	}
	deliveryCode, e := open(f.s.Key, id, "delivery", encrypted)
	if e != nil {
		t.Fatal(e)
	}
	a = action(t, f, id, f.driver, "deliver", deliveryCode, f.proof(t, id, "delivery"), 0)
	if e = f.s.Act(ctx, f.driver, id, a); e == nil {
		t.Fatal("uncollected cash completed")
	}
	a.CollectedKobo = 240000
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	v, e = f.s.Get(ctx, f.owner, id)
	if e != nil || v.Stage != "delivered" || v.ProviderVerified {
		t.Fatalf("bad final state %+v %v", v, e)
	}
	issue := action(t, f, id, f.owner, "issue", "", "", 0)
	issue.Reason = "Package damaged"
	if e = f.s.Act(ctx, f.owner, id, issue); e != nil {
		t.Fatal(e)
	}
	if e = f.s.Act(ctx, f.owner, id, issue); e != nil {
		t.Fatal(e)
	}
	var issues, collections int
	if e = f.p.QueryRow(ctx, `SELECT (SELECT count(*) FROM delivery_issues WHERE trip_id=$1::uuid),(SELECT count(*) FROM delivery_collections WHERE trip_id=$1::uuid)`, id).Scan(&issues, &collections); e != nil || issues != 1 || collections != 1 {
		t.Fatalf("issue=%d collections=%d error=%v", issues, collections, e)
	}
	var earnings int64
	if e = f.p.QueryRow(ctx, `SELECT earnings_kobo FROM driver_trip_earnings WHERE trip_id=$1::uuid`, id).Scan(&earnings); e != nil || earnings != 240000 {
		t.Fatalf("earnings %d %v", earnings, e)
	}
}

func TestDeliveryArrivalProjectsPreciseRiderNotification(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	id := f.book(t)
	f.assign(t, id)
	if err := f.s.Act(ctx, f.driver, id, action(t, f, id, f.driver, "arrive", "", "", 0)); err != nil {
		t.Fatal(err)
	}
	var title string
	if err := f.p.QueryRow(ctx, `SELECT title FROM rider_notifications WHERE rider_id=$1::uuid AND data->'target'->>'id'=$2 ORDER BY id DESC LIMIT 1`, f.owner, id).Scan(&title); err != nil || title != "Rider arrived" {
		t.Fatalf("arrival notification: %q %v", title, err)
	}
}
func TestScheduledDeliveryRouteAndExpiry(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.draft.Service = "scheduled"
	f.draft.PickupAt = time.Now().Add(96 * time.Hour)
	id := f.book(t)
	r, e := f.s.PlanRoute(ctx, f.driver, PlannedRoute{Origin: f.draft.Pickup, Destination: f.draft.Dropoff, DepartureAt: f.draft.PickupAt.Add(-time.Hour), ArrivalAt: f.draft.PickupAt.Add(time.Hour)})
	if e != nil {
		t.Fatal(e)
	}
	if e = f.s.NotifyScheduled(ctx, 100); e != nil {
		t.Fatal(e)
	}
	if e = f.s.NotifyScheduled(ctx, 100); e != nil {
		t.Fatal(e)
	}
	var notifications int
	if e = f.p.QueryRow(ctx, `SELECT count(*) FROM delivery_offer_notifications WHERE trip_id=$1::uuid AND route_id=$2::uuid`, id, r).Scan(&notifications); e != nil || notifications != 1 {
		t.Fatalf("scheduled notification retry %d %v", notifications, e)
	}
	offers, e := f.s.AvailableScheduled(ctx, f.driver, r)
	if e != nil || len(offers) != 1 {
		t.Fatalf("offers %+v %v", offers, e)
	}
	var rev int64
	if e = f.p.QueryRow(ctx, `SELECT t.version+j.version FROM trips t JOIN delivery_jobs j ON j.trip_id=t.id WHERE t.id=$1::uuid`, id).Scan(&rev); e != nil {
		t.Fatal(e)
	}
	if e = f.s.Claim(ctx, f.driver, id, r, rev); e != nil {
		t.Fatal(e)
	}
	if e = Maintain(ctx, f.p, 100); e != nil {
		t.Fatal(e)
	}
	var state string
	if e = f.p.QueryRow(ctx, `SELECT status FROM trips WHERE id=$1::uuid`, id).Scan(&state); e != nil || state != "delivery_waiting" {
		t.Fatalf("premature dispatch %s %v", state, e)
	}
	if _, e = f.p.Exec(ctx, `UPDATE delivery_jobs SET pickup_at=now()+INTERVAL '10 minutes' WHERE trip_id=$1::uuid`, id); e != nil {
		t.Fatal(e)
	}
	if e = Maintain(ctx, f.p, 100); e != nil {
		t.Fatal(e)
	}
	if e = f.p.QueryRow(ctx, `SELECT status FROM trips WHERE id=$1::uuid`, id).Scan(&state); e != nil || state != "pending" {
		t.Fatalf("not dispatched %s %v", state, e)
	}
}

func TestDeliveryActualDispatchAndCancellationRelease(t *testing.T) {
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
	exec(`INSERT INTO service_commission_policies(id,service,market_code,enabled,commission_bps,cancellation_before_pickup_bps,return_fare_bps,reason,created_by)VALUES($1::uuid,'logistics.express',$2,true,2000,0,2500,'Synthetic acceptance fee',$3::uuid)`, uuid.NewString(), f.market, f.admin)
	drivers := driverrepo.NewPostgresDriverRepository(f.p)
	booked := func() (string, []byte) {
		t.Helper()
		id := f.book(t)
		var payload []byte
		if e := f.p.QueryRow(ctx, `SELECT payload FROM trip_event_outbox WHERE trip_id=$1::uuid AND topic=$2 ORDER BY id LIMIT 1`, id, contracts.TripEventCreated).Scan(&payload); e != nil {
			t.Fatal(e)
		}
		return id, payload
	}
	// Offers go only to partners who can cover the commission (no negative
	// allowance in this market): ₦479.99 cannot cover ₦480.
	exec(`INSERT INTO driver_operating_accounts(driver_id,balance_kobo)VALUES($1::uuid,47999)`, f.driver)
	id, payload := booked()
	if c, e := drivers.MatchAndReserve(ctx, id, "logistics", 15.5, 124.5, 15000, 20*time.Second, payload); e == nil {
		t.Fatalf("offered without commission funds: %+v", c)
	}
	exec(`UPDATE driver_operating_accounts SET balance_kobo=48000 WHERE driver_id=$1::uuid`, f.driver)
	id, payload = booked()
	candidate, e := drivers.MatchAndReserve(ctx, id, "logistics", 15.5, 124.5, 15000, 20*time.Second, payload)
	if e != nil || candidate.Driver.Id != f.driver {
		t.Fatalf("actual dispatch %+v %v", candidate, e)
	}
	var offer []byte
	if e = f.p.QueryRow(ctx, `SELECT trip_payload FROM driver_assignments WHERE trip_id=$1::uuid`, id).Scan(&offer); e != nil {
		t.Fatal(e)
	}
	if !bytes.Contains(offer, []byte(`"delivery"`)) {
		t.Fatal("offer missing delivery context")
	}
	var decoded map[string]any
	if e = json.Unmarshal(offer, &decoded); e != nil {
		t.Fatal(e)
	}
	trips := triprepo.NewPostgresRepository(f.p)
	if _, e = trips.UpdateWithDriver(ctx, id, &tripproto.TripDriver{Id: f.driver}); e != nil {
		t.Fatal(e)
	}
	snap, e := f.s.Get(ctx, f.owner, id)
	if e != nil || snap.Stage != "assigned" {
		t.Fatalf("accept state %+v %v", snap, e)
	}
	if e = f.s.Act(ctx, f.owner, id, Action{RequestID: uuid.NewString(), ExpectedRevision: snap.Revision, Action: "cancel", Reason: "Sender cancelled before collection"}); e != nil {
		t.Fatal(e)
	}
	var available bool
	if e = f.p.QueryRow(ctx, `SELECT available FROM drivers WHERE id=$1::uuid`, f.driver).Scan(&available); e != nil || !available {
		t.Fatalf("cancel release %v %v", available, e)
	}
}
func TestDeliveryCodeLockoutAndFrozenPackagePhoto(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	photo, e := f.s.ReservePackagePhoto(ctx, f.owner, UploadRequest{ContentType: "image/png", SizeBytes: int64(b.Len())})
	if e != nil {
		t.Fatal(e)
	}
	if e = f.s.Files.Put(ctx, photo.URL, "image/png", bytes.NewReader(b.Bytes()), int64(b.Len())); e != nil {
		t.Fatal(e)
	}
	f.draft.PhotoID = photo.ID
	id := f.book(t)
	if _, e = f.s.PackagePhoto(ctx, f.other, id); e == nil {
		t.Fatal("foreign package photo access")
	}
	read, e := f.s.PackagePhoto(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	if read["url"] == photo.URL {
		t.Fatal("photo not frozen")
	}
	if e = f.s.Files.Put(ctx, photo.URL, "image/png", strings.NewReader("changed"), 7); e != nil {
		t.Fatal(e)
	}
	f.assign(t, id)
	snap, e := f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	bad := "999999"
	if snap.PickupCode == bad {
		bad = "000000"
	}
	u := f.proof(t, id, "pickup")
	for i := 0; i < 5; i++ {
		a := action(t, f, id, f.driver, "collect", bad, u, 0)
		if e = f.s.Act(ctx, f.driver, id, a); e == nil {
			t.Fatal("wrong code accepted")
		}
	}
	a := action(t, f, id, f.driver, "collect", snap.PickupCode, u, 0)
	e = f.s.Act(ctx, f.driver, id, a)
	p, ok := e.(*Problem)
	if !ok || p.Code != "delivery_code_locked" {
		t.Fatalf("lockout missing %v", e)
	}
	snap, e = f.s.Get(ctx, f.owner, id)
	if e != nil || snap.Stage != "assigned" {
		t.Fatal("locked code changed custody", e)
	}
}
func TestDeliveryConcurrentBookingAndPrepaidReturn(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.draft.PaymentMethod = "prepaid"
	q, e := f.s.Quote(ctx, f.owner, f.draft)
	if e != nil {
		t.Fatal(e)
	}
	ids := make(chan string, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); id, e := f.s.Book(ctx, f.owner, q.ID); ids <- id; errs <- e }()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	var id string
	for v := range ids {
		if id != "" && v != id {
			t.Fatal("duplicate booking")
		}
		id = v
	}
	// Simulate already independently verified provider evidence. The provider
	// HTTP verification path is covered in payment-service's integration test.
	var config int64
	if e = f.p.QueryRow(ctx, `INSERT INTO admin_monnify_settings(enabled,trip_payments_enabled,environment)VALUES(false,false,'sandbox')RETURNING version`).Scan(&config); e != nil {
		t.Fatal(e)
	}
	if _, e = f.p.Exec(ctx, `INSERT INTO delivery_payments(trip_id,payment_reference,transaction_reference,amount_kobo,monnify_config_version,status,verified_at)VALUES($1::uuid,$2,$3,240000,$4,'paid',now())`, id, "test-delivery-"+id, "test-delivery-txn-"+id, config); e != nil {
		t.Fatal(e)
	}
	tx, e := f.p.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = MarkPaid(ctx, tx, id); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	f.assign(t, id)
	v, e := f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	a := action(t, f, id, f.driver, "collect", v.PickupCode, f.proof(t, id, "pickup"), 0)
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	a = action(t, f, id, f.driver, "start_return", "", "", 0)
	a.Reason = "Recipient unavailable"
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	v, e = f.s.Get(ctx, f.owner, id)
	if e != nil || len(v.ReturnCode) != 6 {
		t.Fatal("return code missing", e)
	}
	a = action(t, f, id, f.driver, "return", v.ReturnCode, f.proof(t, id, "return"), 0)
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	var balance, refund int64
	if e = f.p.QueryRow(ctx, `SELECT balance_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid`, f.driver).Scan(&balance); e != nil || balance != 60000 {
		t.Fatalf("return earning %d %v", balance, e)
	}
	if e = f.p.QueryRow(ctx, `SELECT amount_kobo FROM delivery_refunds WHERE trip_id=$1::uuid`, id).Scan(&refund); e != nil || refund != 180000 {
		t.Fatalf("return refund %d %v", refund, e)
	}
	if balance+refund != 240000 {
		t.Fatal("funds not conserved")
	}
}

type captureSMS struct {
	phone, code string
	calls       int
}

func (s *captureSMS) SendOTP(_ context.Context, phone, code string) error {
	s.phone = phone
	s.code = code
	s.calls++
	return nil
}
func TestDeliveryRecipientAuthorizationAndCodeRecovery(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if e := f.p.QueryRow(ctx, `SELECT phone_e164 FROM users WHERE id=$1::uuid`, f.other).Scan(&f.draft.RecipientPhone); e != nil {
		t.Fatal(e)
	}
	sms := &captureSMS{}
	f.s.SMS = sms
	id := f.book(t)
	f.assign(t, id)
	v, e := f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}

	if e = f.s.CheckTrackingRecipientPhone(ctx, v.TrackingToken, f.draft.RecipientPhone); e != nil {
		t.Fatal(e)
	}
	if e = f.s.CheckTrackingRecipientPhone(ctx, v.TrackingToken, "+2348000000000"); e == nil {
		t.Fatal("unrelated phone allowed verification")
	}
	if _, e = f.s.Recipient(ctx, f.other, id); e != nil {
		t.Fatal(e)
	}

	f.s.TrackingOrigin = "https://heygo.ng"
	branded, e := f.s.Get(ctx, f.owner, id)
	if e != nil || branded.TrackingURL != "https://heygo.ng/t/"+branded.TrackingToken {
		t.Fatal("missing website tracking link", e)
	}
	old := v.PickupCode
	if e = f.s.ResetCode(ctx, f.driver, id, "pickup", uuid.NewString(), v.Revision); e == nil {
		t.Fatal("partner rotated sender code")
	}
	request := uuid.NewString()
	if e = f.s.ResetCode(ctx, f.owner, id, "pickup", request, v.Revision); e != nil {
		t.Fatal(e)
	}
	if e = f.s.ResetCode(ctx, f.owner, id, "pickup", request, v.Revision); e != nil {
		t.Fatal("reset replay", e)
	}
	v, e = f.s.Get(ctx, f.owner, id)
	if e != nil || len(v.PickupCode) != 6 {
		t.Fatal(e)
	}
	if v.PickupCode == old {
		t.Fatal("reset retained old pickup code")
	}
	if e = f.s.Act(ctx, f.driver, id, action(t, f, id, f.driver, "collect", v.PickupCode, f.proof(t, id, "pickup"), 0)); e != nil {
		t.Fatal(e)
	}
	if _, e = f.s.Recipient(ctx, f.owner, id); e == nil {
		t.Fatal("sender impersonated recipient")
	}
	if _, e = f.s.Recipient(ctx, f.other, id); e != nil {
		t.Fatal(e)
	}
	if _, e = f.s.RecipientContact(ctx, f.owner, id); e == nil {
		t.Fatal("sender accessed recipient contact")
	}
	if _, e = f.s.RecipientContact(ctx, f.other, id); e != nil {
		t.Fatal("recipient contact unavailable", e)
	}

	if _, e = f.p.Exec(ctx, `UPDATE drivers SET location=ST_SetSRID(ST_MakePoint($2,$3),4326)::geography,last_seen_at=now() WHERE id=$1::uuid`, f.driver, f.draft.Pickup.Longitude, f.draft.Pickup.Latitude); e != nil {
		t.Fatal(e)
	}
	moving, e := f.s.Recipient(ctx, f.other, id)
	if e != nil || moving["arrivalAt"] == nil {
		t.Fatal("missing fresh arrival estimate", e)
	}
	if _, e = f.p.Exec(ctx, `UPDATE drivers SET last_seen_at=now()-INTERVAL '1 minute' WHERE id=$1::uuid`, f.driver); e != nil {
		t.Fatal(e)
	}
	stale, e := f.s.Recipient(ctx, f.other, id)
	if e != nil {
		t.Fatal(e)
	}
	if stale["arrivalAt"] != nil || stale["riderLocation"] != nil {
		t.Fatal("stale rider position presented as live")
	}

	if e = f.s.RequestCode(ctx, f.owner, id, "delivery"); e == nil {
		t.Fatal("sender requested recipient code")
	}
	if e = f.s.RequestCode(ctx, f.other, id, "delivery"); e != nil {
		t.Fatal(e)
	}
	if sms.phone != f.draft.RecipientPhone || len(sms.code) != 6 || sms.calls != 1 {
		t.Fatal("recipient code not scoped")
	}
	if e = f.s.RequestCode(ctx, f.other, id, "delivery"); e == nil {
		t.Fatal("SMS cooldown bypassed")
	}
	if _, e = f.s.Get(ctx, f.other, id); e == nil {
		t.Fatal("recipient read sender snapshot")
	}
	b := RecipientRequest{RequestID: uuid.NewString(), Kind: "alternative_receiver", Details: "Please contact me about changing who receives it"}
	if e = f.s.RecipientRequest(ctx, f.other, id, b); e != nil {
		t.Fatal(e)
	}
	if e = f.s.RecipientRequest(ctx, f.other, id, b); e != nil {
		t.Fatal(e)
	}
	v, e = f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	oldDeliveryCode := sms.code
	if e = f.s.ResetCode(ctx, f.other, id, "delivery", uuid.NewString(), v.Revision); e != nil {
		t.Fatal(e)
	}
	if sms.calls != 1 {
		t.Fatal("reset sent an SMS")
	}
	updated, e := f.s.Get(ctx, f.owner, id)
	if e != nil || updated.Revision <= v.Revision {
		t.Fatal("reset did not advance revision", e)
	}
	var secret []byte
	if e = f.p.QueryRow(ctx, `SELECT delivery_secret FROM delivery_jobs WHERE trip_id=$1::uuid`, id).Scan(&secret); e != nil {
		t.Fatal(e)
	}
	newCode, e := open(f.s.Key, id, "delivery", secret)
	if e != nil || newCode == oldDeliveryCode {
		t.Fatal("reset retained old delivery code", e)
	}
	public, e := f.s.Recipient(ctx, f.other, id)
	if e != nil {
		t.Fatal(e)
	}
	encoded, e := json.Marshal(public)
	if e != nil || !strings.Contains(string(encoded), newCode) {
		t.Fatal("verified recipient did not receive replacement code", e)
	}

	if e = f.s.RecipientRate(ctx, f.other, id, 4); e == nil {
		t.Fatal("rated before delivery")
	}
	inbox, e := f.s.RecipientList(ctx, f.other)
	if e != nil || len(inbox) != 1 {
		t.Fatal("missing recipient inbox", e)
	}
	senderInbox, e := f.s.RecipientList(ctx, f.owner)
	if e != nil || len(senderInbox) != 0 {
		t.Fatal("sender listed as recipient", e)
	}
	tracking, e := f.s.Track(ctx, updated.TrackingToken)
	if e != nil {
		t.Fatal(e)
	}
	if _, ok := tracking["deliveryCode"]; ok {
		t.Fatal("public tracking exposed custody code")
	}
	a := action(t, f, id, f.driver, "deliver", oldDeliveryCode, f.proof(t, id, "delivery"), 240000)
	if e = f.s.Act(ctx, f.driver, id, a); e == nil {
		t.Fatal("old delivery code still valid")
	}
	a = action(t, f, id, f.driver, "deliver", newCode, f.proof(t, id, "delivery"), 240000)
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	completed, e := f.s.Recipient(ctx, f.other, id)
	if e != nil {
		t.Fatal(e)
	}
	if _, ok := completed["deliveryCode"]; ok {
		t.Fatal("completed recipient received code")
	}
	if _, e = f.s.RecipientContact(ctx, f.other, id); e == nil {
		t.Fatal("contact remained available after completion")
	}

	if e = f.s.RecipientRate(ctx, f.owner, id, 5); e == nil {
		t.Fatal("sender submitted recipient rating")
	}
	if e = f.s.RecipientRate(ctx, f.other, id, 4); e != nil {
		t.Fatal(e)
	}
	completed, e = f.s.Recipient(ctx, f.other, id)
	if e != nil || completed["submittedRating"] != float64(4) {
		t.Fatal("rating not persisted", e)
	}
	if e = f.s.RecipientRequest(ctx, f.other, id, RecipientRequest{RequestID: uuid.NewString(), Kind: "problem", Details: "Delivered package damaged"}); e != nil {
		t.Fatal(e)
	}

}
func TestDeliveryScheduledClaimConcurrencyAndChanges(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.draft.Service = "scheduled"
	f.draft.PickupAt = time.Now().Add(96 * time.Hour)
	id := f.book(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := f.p.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status)VALUES($1::uuid,'approved')`, f.other)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes)VALUES($1::uuid,'bicycle','packages','box',10000,1,ARRAY['small'])`, f.other)
	approveTestPartner(t, f.p, f.other)
	v, e := f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	change := Change{RequestID: uuid.NewString(), ExpectedRevision: v.Revision, SenderName: f.draft.SenderName, SenderPhone: f.draft.SenderPhone, RecipientName: "New recipient", RecipientPhone: f.draft.RecipientPhone, PickupAt: f.draft.PickupAt.Add(24 * time.Hour)}
	if e = f.s.Change(ctx, f.owner, id, change); e != nil {
		t.Fatal(e)
	}
	if e = f.s.Change(ctx, f.owner, id, change); e != nil {
		t.Fatal(e)
	}
	change.RecipientName = "Different retry"
	if e = f.s.Change(ctx, f.owner, id, change); e == nil {
		t.Fatal("changed body reused request ID")
	}
	v, e = f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	planned := PlannedRoute{Origin: f.draft.Pickup, Destination: f.draft.Dropoff, DepartureAt: v.PickupAt.Add(-time.Hour), ArrivalAt: v.PickupAt.Add(time.Hour)}
	r1, e := f.s.PlanRoute(ctx, f.driver, planned)
	if e != nil {
		t.Fatal(e)
	}
	r2, e := f.s.PlanRoute(ctx, f.other, planned)
	if e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, entry := range [][2]string{{f.driver, r1}, {f.other, r2}} {
		wg.Add(1)
		go func(actor, route string) { defer wg.Done(); results <- f.s.Claim(ctx, actor, id, route, v.Revision) }(entry[0], entry[1])
	}
	wg.Wait()
	close(results)
	success := 0
	for e := range results {
		if e == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("claims won %d", success)
	}
	var winner string
	if e = f.p.QueryRow(ctx, `SELECT claimed_driver_id::text FROM delivery_jobs WHERE trip_id=$1::uuid`, id).Scan(&winner); e != nil {
		t.Fatal(e)
	}
	claim, e := f.s.Get(ctx, winner, id)
	if e != nil || claim.Draft.RecipientPhone != "" || claim.Draft.Pickup.Address != "" || len(claim.Route) != 0 {
		t.Fatal("claim leaked private contact/navigation", e)
	}
}

func TestDeliveryArrearsPreserveRefundReservation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	id := f.book(t)
	tx, e := f.p.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := tx.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	rule := uuid.NewString()
	exec(`INSERT INTO driver_operating_accounts(driver_id,balance_kobo,refund_reserved_kobo)VALUES($1::uuid,10000,8000)`, f.driver)
	exec(`INSERT INTO statutory_charge_rules(id,ledger_code,version,name,authority,jurisdiction,calculation_type,calculation_base,calculation_config,bearer,funding_source,status,effective_from,created_by)VALUES($1::uuid,$1,1,'Synthetic fee','Test','Test','fixed','fare','{"amountKobo":6000}','driver','operating_balance','draft',now(),$2::uuid)`, rule, f.admin)
	exec(`INSERT INTO trip_statutory_charges(id,trip_id,rule_id,driver_id,amount_kobo,bearer,funding_source,rule_snapshot)VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,6000,'driver','operating_balance','{}')`, uuid.NewString(), id, rule, f.driver)
	var balance int64
	if e = tx.QueryRow(ctx, `SELECT balance_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid FOR UPDATE`, f.driver).Scan(&balance); e != nil {
		t.Fatal(e)
	}
	if e = statutory.RepayArrears(ctx, tx, f.driver, "delivery_collection", &balance); e != nil {
		t.Fatal(e)
	}
	if balance != 8000 {
		t.Fatalf("reserved funds spent: %d", balance)
	}
	var paid int64
	if e = tx.QueryRow(ctx, `SELECT COALESCE(sum(amount_kobo),0)::bigint FROM statutory_charge_repayments WHERE driver_id=$1::uuid`, f.driver).Scan(&paid); e != nil || paid != 2000 {
		t.Fatalf("repayment %d %v", paid, e)
	}
}

func TestDeliveryBookingRequiresAccountName(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	q, e := f.s.Quote(ctx, f.owner, f.draft)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.p.Exec(ctx, `DELETE FROM rider_profiles WHERE rider_id=$1::uuid`, f.owner); e != nil {
		t.Fatal(e)
	}
	if _, e = f.s.Quote(ctx, f.owner, f.draft); e == nil {
		t.Fatal("quote allowed without account name")
	}
	if _, e = f.s.Book(ctx, f.owner, q.ID); e == nil {
		t.Fatal("booking allowed without account name")
	}
	if _, e = f.p.Exec(ctx, `INSERT INTO rider_profiles(rider_id,display_name)VALUES($1::uuid,'Ada')`, f.owner); e != nil {
		t.Fatal(e)
	}
	if _, e = f.s.Book(ctx, f.owner, q.ID); e != nil {
		t.Fatal(e)
	}
}

func TestCashCommissionReservationAndReturn(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, e := f.p.Exec(ctx, `INSERT INTO service_commission_policies(id,service,market_code,enabled,commission_bps,cancellation_before_pickup_bps,return_fare_bps,reason,created_by)VALUES($1::uuid,'logistics.express',$2,true,2000,0,2500,'Synthetic 20 percent commission; quarter fare on return',$3::uuid)`, uuid.NewString(), f.market, f.admin); e != nil {
		t.Fatal(e)
	}
	if _, e := f.p.Exec(ctx, `INSERT INTO driver_operating_accounts(driver_id,balance_kobo,refund_reserved_kobo)VALUES($1::uuid,60000,10000)`, f.driver); e != nil {
		t.Fatal(e)
	}
	id := f.book(t)
	reserve := func(job string) error {
		tx, e := f.p.Begin(ctx)
		if e != nil {
			return e
		}
		defer tx.Rollback(ctx)
		if e = commission.ReserveDelivery(ctx, tx, job, f.driver); e != nil {
			return e
		}
		return tx.Commit(ctx)
	}
	if e := reserve(id); e != nil {
		t.Fatal(e)
	}
	if e := reserve(id); e != nil {
		t.Fatal(e)
	}
	var held int64
	if e := f.p.QueryRow(ctx, `SELECT commission_reserved_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid`, f.driver).Scan(&held); e != nil || held != 48000 {
		t.Fatalf("held %d %v", held, e)
	}
	// Repricing reserves only the difference; unaffordable increases roll back.
	var policy string
	if e := f.p.QueryRow(ctx, `SELECT q.commission_policy_id::text FROM delivery_quotes q JOIN delivery_jobs j ON j.quote_id=q.id WHERE j.trip_id=$1::uuid`, id).Scan(&policy); e != nil {
		t.Fatal(e)
	}
	resize := func(amount int64) error {
		tx, e := f.p.Begin(ctx)
		if e != nil {
			return e
		}
		defer tx.Rollback(ctx)
		if e = commission.Reserve(ctx, tx, id, f.driver, policy, amount); e != nil {
			return e
		}
		return tx.Commit(ctx)
	}
	if e := resize(50000); e != nil {
		t.Fatal(e)
	}
	if e := resize(51000); !errors.Is(e, commission.ErrInsufficientBalance) {
		t.Fatalf("unfunded repricing accepted: %v", e)
	}
	if e := resize(48000); e != nil {
		t.Fatal(e)
	}
	second := f.book(t)
	if e := reserve(second); !errors.Is(e, commission.ErrInsufficientBalance) {
		t.Fatalf("second booking spent held funds: %v", e)
	}
	f.assign(t, id)
	v, e := f.s.Get(ctx, f.owner, id)
	if e != nil {
		t.Fatal(e)
	}
	a := action(t, f, id, f.driver, "collect", v.PickupCode, f.proof(t, id, "pickup"), 0)
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	a = action(t, f, id, f.driver, "start_return", "", "", 0)
	a.Reason = "Recipient unavailable"
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	v, e = f.s.Get(ctx, f.owner, id)
	if e != nil || v.CollectionKobo != 60000 {
		t.Fatalf("return collection %+v %v", v, e)
	}
	a = action(t, f, id, f.driver, "return", v.ReturnCode, f.proof(t, id, "return"), 0)
	if e = f.s.Act(ctx, f.driver, id, a); e == nil {
		t.Fatal("return payment confirmation bypassed")
	}
	a.CollectedKobo = 60000
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	if e = f.s.Act(ctx, f.driver, id, a); e != nil {
		t.Fatal(e)
	}
	var balance, fee, gross int64
	if e = f.p.QueryRow(ctx, `SELECT a.balance_kobo,a.commission_reserved_kobo,e.commission_kobo,e.fare_kobo FROM driver_operating_accounts a JOIN driver_trip_earnings e ON e.driver_id=a.driver_id WHERE e.trip_id=$1::uuid`, id).Scan(&balance, &held, &fee, &gross); e != nil || balance != 48000 || held != 0 || fee != 12000 || gross != 60000 {
		t.Fatalf("balance=%d held=%d fee=%d gross=%d error=%v", balance, held, fee, gross, e)
	}
	// Another accepted booking's reservation is released in full before pickup.
	if _, e = f.p.Exec(ctx, `UPDATE driver_operating_accounts SET balance_kobo=100000 WHERE driver_id=$1::uuid`, f.driver); e != nil {
		t.Fatal(e)
	}
	if e = reserve(second); e != nil {
		t.Fatal(e)
	}
	a = action(t, f, second, f.owner, "cancel", "", "", 0)
	if e = f.s.Act(ctx, f.owner, second, a); e != nil {
		t.Fatal(e)
	}
	if e = f.p.QueryRow(ctx, `SELECT commission_reserved_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid`, f.driver).Scan(&held); e != nil || held != 0 {
		t.Fatalf("cancel retained reservation %d %v", held, e)
	}
}

func TestPaymentMethodsChangeForNewBookingsOnly(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	setMethods := func(methods []string) {
		t.Helper()
		_, e := f.p.Exec(ctx, `INSERT INTO delivery_rate_policies(market_code,service,size,enabled,base_kobo,per_km_kobo,max_weight_grams,max_distance_meters,minimum_advance_hours,commission_bps,return_earning_bps,payment_methods,created_by,reason)
 SELECT market_code,service,size,enabled,base_kobo,per_km_kobo,max_weight_grams,max_distance_meters,minimum_advance_hours,commission_bps,return_earning_bps,$2,created_by,'Synthetic payment toggle' FROM delivery_rate_policies WHERE market_code=$1 AND service='express' ORDER BY version DESC LIMIT 1`, f.market, methods)
		if e != nil {
			t.Fatal(e)
		}
	}
	setMethods([]string{"cash_on_delivery"})
	id := f.book(t)
	stale, e := f.s.Quote(ctx, f.owner, f.draft)
	if e != nil {
		t.Fatal(e)
	}
	setMethods([]string{"prepaid"})
	methods, e := f.s.PaymentOptions(ctx, f.draft)
	if e != nil || len(methods) != 1 || methods[0] != "prepaid" {
		t.Fatalf("options %v %v", methods, e)
	}
	if _, e = f.s.Quote(ctx, f.owner, f.draft); e == nil {
		t.Fatal("disabled cash quoted")
	}
	if _, e = f.s.Book(ctx, f.owner, stale.ID); e == nil {
		t.Fatal("stale cash quote booked")
	}
	v, e := f.s.Get(ctx, f.owner, id)
	if e != nil || v.PaymentMethod != "cash_on_delivery" {
		t.Fatalf("existing booking changed %+v %v", v, e)
	}
	f.draft.PaymentMethod = "prepaid"
	quote, e := f.s.Quote(ctx, f.owner, f.draft)
	if e != nil || quote.PaymentMethod != "prepaid" {
		t.Fatalf("prepaid not enabled %+v %v", quote, e)
	}
	prepaid, e := f.s.Book(ctx, f.owner, quote.ID)
	if e != nil {
		t.Fatal(e)
	}
	setMethods([]string{"cash_on_delivery"})
	v, e = f.s.Get(ctx, f.owner, prepaid)
	if e != nil || v.Stage != "awaiting_payment" || v.PaymentMethod != "prepaid" {
		t.Fatalf("existing payment terms changed %+v %v", v, e)
	}
	if _, e = f.s.Quote(ctx, f.owner, f.draft); e == nil {
		t.Fatal("disabled prepaid quoted")
	}
}

// approveTestPartner gives a partner the normal approval a delivery needs
// (migration 166): an approved, inspected vehicle and an approved application.
// A bicycle needs no licence or vehicle papers by default.
func approveTestPartner(t *testing.T, p *pgxpool.Pool, driver string) {
	t.Helper()
	ctx := context.Background()
	if _, e := p.Exec(ctx, `WITH v AS (INSERT INTO driver_vehicle_records(id,driver_id,make,model,plate,is_active,review_status,approval_status,approved_at)VALUES(gen_random_uuid(),$1::uuid,'Test','Bicycle','',true,'approved','approved',now()+INTERVAL '1 hour') RETURNING id,inspection_revision)
 INSERT INTO driver_inspections_records(id,driver_id,vehicle_id,status,vehicle_revision) SELECT gen_random_uuid(),$1::uuid,id,'completed',inspection_revision FROM v`, driver); e != nil {
		t.Fatal(e)
	}
	if _, e := p.Exec(ctx, `UPDATE driver_profiles SET manual_verification_status='approved',admin_status='approved',updated_at=now(),admin_reviewed_at=now() WHERE driver_id=$1::uuid`, driver); e != nil {
		t.Fatal(e)
	}
}

// A partner may take a cash delivery's commission down to the market's
// approved negative floor (here -₦500), and only receives offers whose
// commission fits within it.
func TestCommissionUsesNegativeFloor(t *testing.T) {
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
	exec(`UPDATE operating_balance_policies SET effective_until=now() WHERE market_code=$1 AND effective_until IS NULL`, f.market)
	exec(`INSERT INTO operating_balance_policies(id,market_code,version,minimum_kobo,warning_kobo,allow_negative,maximum_negative_kobo,status,effective_from,created_by,approved_by,approved_at)VALUES($1::uuid,$2,2,0,0,true,50000,'approved',now(),$3::uuid,$4::uuid,now())`, uuid.NewString(), f.market, f.admin, approver)
	exec(`INSERT INTO service_commission_policies(id,service,market_code,enabled,commission_bps,cancellation_before_pickup_bps,return_fare_bps,reason,created_by)VALUES($1::uuid,'logistics.express',$2,true,2000,0,2500,'Synthetic 20 percent commission',$3::uuid)`, uuid.NewString(), f.market, f.admin)
	exec(`INSERT INTO driver_live_locations(driver_id,location)VALUES($1::uuid,ST_SetSRID(ST_MakePoint(124.5,15.5),4326)::geography)`, f.driver)
	exec(`INSERT INTO driver_socket_sessions(driver_id,session_id,expires_at)VALUES($1::uuid,$2::uuid,now()+INTERVAL '1 hour')`, f.driver, uuid.NewString())
	exec(`UPDATE drivers SET available=true,status='available',online_requested=true,online_market_code=$2,location=ST_SetSRID(ST_MakePoint(124.5,15.5),4326)::geography WHERE id=$1::uuid`, f.driver, f.market)
	// Already -₦100: still online-eligible, but ₦480 commission > ₦400 left.
	exec(`INSERT INTO driver_operating_accounts(driver_id,balance_kobo)VALUES($1::uuid,-10000)`, f.driver)
	eligible := func() bool {
		t.Helper()
		var ok bool
		if e := f.p.QueryRow(ctx, `SELECT driver_balance_eligible($1::uuid,$2)`, f.driver, f.market).Scan(&ok); e != nil {
			t.Fatal(e)
		}
		return ok
	}
	if !eligible() {
		t.Fatal("partner above the floor is not eligible")
	}
	id := f.book(t)
	var payload []byte
	if e := f.p.QueryRow(ctx, `SELECT payload FROM trip_event_outbox WHERE trip_id=$1::uuid AND topic=$2 ORDER BY id LIMIT 1`, id, contracts.TripEventCreated).Scan(&payload); e != nil {
		t.Fatal(e)
	}
	drivers := driverrepo.NewPostgresDriverRepository(f.p)
	if c, e := drivers.MatchAndReserve(ctx, id, "logistics", 15.5, 124.5, 15000, 20*time.Second, payload); e == nil {
		t.Fatalf("offered a job whose commission exceeds the floor: %+v", c)
	}
	// At ₦0 the ₦480 commission fits within the -₦500 floor.
	exec(`UPDATE driver_operating_accounts SET balance_kobo=0 WHERE driver_id=$1::uuid`, f.driver)
	id = f.book(t) // the unmatched booking closed with no drivers
	if e := f.p.QueryRow(ctx, `SELECT payload FROM trip_event_outbox WHERE trip_id=$1::uuid AND topic=$2 ORDER BY id LIMIT 1`, id, contracts.TripEventCreated).Scan(&payload); e != nil {
		t.Fatal(e)
	}
	if c, e := drivers.MatchAndReserve(ctx, id, "logistics", 15.5, 124.5, 15000, 20*time.Second, payload); e != nil || c.Driver.Id != f.driver {
		t.Fatalf("no offer at ₦0: %+v %v", c, e)
	}
	trips := triprepo.NewPostgresRepository(f.p)
	if _, e := trips.UpdateWithDriver(ctx, id, &tripproto.TripDriver{Id: f.driver}); e != nil {
		t.Fatalf("accept at ₦0: %v", e)
	}
	var balance, held int64
	if e := f.p.QueryRow(ctx, `SELECT balance_kobo,commission_reserved_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid`, f.driver).Scan(&balance, &held); e != nil || balance != 0 || held != 48000 {
		t.Fatalf("hold balance=%d held=%d %v", balance, held, e)
	}
	// Settling takes the balance negative, within the floor.
	tx, e := f.p.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if e = commission.Settle(ctx, tx, id, 48000); e != nil {
		t.Fatalf("settle within floor: %v", e)
	}
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	if e := f.p.QueryRow(ctx, `SELECT balance_kobo,commission_reserved_kobo FROM driver_operating_accounts WHERE driver_id=$1::uuid`, f.driver).Scan(&balance, &held); e != nil || balance != -48000 || held != 0 {
		t.Fatalf("settled balance=%d held=%d %v", balance, held, e)
	}
	if !eligible() {
		t.Fatal("-₦480 is above the -₦500 floor and should stay eligible")
	}
	exec(`UPDATE driver_operating_accounts SET balance_kobo=-50000 WHERE driver_id=$1::uuid`, f.driver)
	if eligible() {
		t.Fatal("partner at the floor still eligible")
	}
}

func TestDriverCancelsPickupOnlyAfterReportingIssue(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	id := f.book(t)
	f.assign(t, id)
	code := func(e error) string {
		var p *Problem
		if errors.As(e, &p) {
			return p.Code
		}
		return fmt.Sprint(e)
	}
	cancelPickup := func(actor string) error {
		a := action(t, f, id, actor, "cancel_pickup", "", "", 0)
		a.Reason = "Refuse collection"
		return f.s.Act(ctx, actor, id, a)
	}
	if e := cancelPickup(f.driver); code(e) != "delivery_action_unavailable" {
		t.Fatalf("cancelled before arrival: %v", e)
	}
	if e := f.s.Act(ctx, f.driver, id, action(t, f, id, f.driver, "arrive", "", "", 0)); e != nil {
		t.Fatal(e)
	}
	if e := cancelPickup(f.driver); code(e) != "delivery_issue_required" {
		t.Fatalf("cancelled without a reported issue: %v", e)
	}
	issue := action(t, f, id, f.driver, "issue", "", "", 0)
	issue.Reason = "Refuse collection"
	if e := f.s.Act(ctx, f.driver, id, issue); e != nil {
		t.Fatal(e)
	}
	if e := cancelPickup(f.owner); code(e) != "delivery_action_unavailable" {
		t.Fatalf("sender used the driver action: %v", e)
	}
	if e := cancelPickup(f.driver); e != nil {
		t.Fatal(e)
	}
	v, e := f.s.Get(ctx, f.owner, id)
	if e != nil || v.Stage != "cancelled" {
		t.Fatalf("after driver cancel %+v %v", v, e)
	}
	var status, reason string
	if e = f.p.QueryRow(ctx, `SELECT status,cancellation_reason FROM trips WHERE id=$1::uuid`, id).Scan(&status, &reason); e != nil || status != "cancelled" || reason != "Refuse collection" {
		t.Fatalf("trip %q %q %v", status, reason, e)
	}
}
