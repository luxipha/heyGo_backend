package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	driverhandler "github.com/luxipha/heyGo_backend/services/driver-service/handler"
	driverrepo "github.com/luxipha/heyGo_backend/services/driver-service/repo"
	driverservice "github.com/luxipha/heyGo_backend/services/driver-service/service"
	triprepo "github.com/luxipha/heyGo_backend/services/trip-service/repo"
	sharedauth "github.com/luxipha/heyGo_backend/shared/auth"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"github.com/luxipha/heyGo_backend/shared/driverstate"
	"github.com/luxipha/heyGo_backend/shared/observe/logs"
	driverpb "github.com/luxipha/heyGo_backend/shared/proto/driver"
	trippb "github.com/luxipha/heyGo_backend/shared/proto/trip"
	"google.golang.org/grpc"
)

func TestDeliveryOnlyGoOnlineThroughHTTPAndDriverService(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err = logs.Init("logistics-online-test"); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(sharedauth.UnaryServerInterceptor("logistics-local-test")))
	repository := driverrepo.NewPostgresDriverRepository(pool)
	driverhandler.NewgRPCHandler(server, driverservice.NewDriverService(repository))
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()
	t.Setenv("DRIVER_SERVICE_URL", listener.Addr().String())
	t.Setenv("DRIVER_SERVICE_AUDIENCE", "")
	t.Setenv("INTERNAL_SERVICE_TOKEN", "logistics-local-test")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	owner, rider, staff, approver := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	market := "LOG_ONLINE_" + uuid.NewString()
	// Retire only this test's market so reruns cannot create overlapping markets.
	defer pool.Exec(context.Background(), `UPDATE trip_geofences SET effective_until=NOW() WHERE code=$1 AND kind='market' AND effective_until IS NULL`, market)
	for _, id := range []string{staff, approver} {
		exec(`INSERT INTO admin_users(id,username,password_hash) VALUES($1::uuid,$1,'test')`, id)
	}
	for _, id := range []string{owner, rider} {
		exec(`INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::uuid,$1,$1,ARRAY['driver','rider'])`, id)
	}
	exec(`UPDATE users SET phone_verified_at=NOW(),phone_e164=$2 WHERE id=$1::uuid`, owner, fmt.Sprintf("+23482%07d", time.Now().UnixNano()%10000000))
	exec(`INSERT INTO driver_profiles(driver_id,manual_verification_status,display_name) VALUES($1::uuid,'approved','Synthetic courier')`, owner)
	exec(`INSERT INTO logistics_partner_profiles(driver_id,wheel_type,purpose,carrier,max_weight_grams,package_slots,sizes) VALUES($1::uuid,'bicycle','packages','box',10000,2,ARRAY['small'])`, owner)
	exec(`INSERT INTO trip_geofences(id,kind,code,name,version,boundary,status,effective_from,created_by,approved_by,approved_at) VALUES($1::uuid,'market',$2,$2,1,ST_GeomFromText('MULTIPOLYGON(((130 20,131 20,131 21,130 21,130 20)))',4326),'approved',NOW()-INTERVAL '1 day',$3::uuid,$4::uuid,NOW())`, uuid.NewString(), market, staff, approver)
	exec(`INSERT INTO operating_balance_policies(id,market_code,version,minimum_kobo,warning_kobo,allow_negative,maximum_negative_kobo,status,effective_from,created_by,approved_by,approved_at) VALUES($1::uuid,$2,1,0,0,false,0,'approved',NOW()-INTERVAL '1 day',$3::uuid,$4::uuid,NOW())`, uuid.NewString(), market, staff, approver)
	// The normal approval (migration 166): an approved, inspected bicycle and an
	// approved application. No separate delivery review.
	exec(`WITH v AS (INSERT INTO driver_vehicle_records(id,driver_id,make,model,plate,is_active,review_status,approval_status,approved_at) VALUES(gen_random_uuid(),$1::uuid,'Test','Bicycle','',true,'approved','approved',NOW()+INTERVAL '1 hour') RETURNING id,inspection_revision)
 INSERT INTO driver_inspections_records(id,driver_id,vehicle_id,status,vehicle_revision) SELECT gen_random_uuid(),$1::uuid,id,'completed',inspection_revision FROM v`, owner)
	exec(`UPDATE driver_profiles SET admin_status='approved',updated_at=NOW(),admin_reviewed_at=NOW() WHERE driver_id=$1::uuid`, owner)
	state, err := driverstate.Read(ctx, pool, owner)
	if err != nil {
		t.Fatal(err)
	}
	if state.EligibleToDrive || !state.EligibleToDeliver || !state.EligibleToGoOnline {
		t.Fatalf("capabilities before first GPS: %+v", state)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	auth := gatewayauth.NewMiddleware(contractTestVerifier{}, safetyContactTestUsers{id: owner})
	registerDriverRoutes(router.Group("/", auth.Authenticate), pool, nil)
	call := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	if w := call("POST", "/driver/availability", `{"available":true}`, 409); !strings.Contains(w.Body.String(), "socket_required") {
		t.Fatal(w.Body.String())
	}
	exec(`INSERT INTO driver_socket_sessions(driver_id,session_id,expires_at) VALUES($1::uuid,$2::uuid,NOW()+INTERVAL '1 hour')`, owner, uuid.NewString())
	if w := call("POST", "/driver/availability", `{"available":true}`, 409); !strings.Contains(w.Body.String(), "location_required") {
		t.Fatal(w.Body.String())
	}
	exec(`INSERT INTO driver_live_locations(driver_id,location,recorded_at) VALUES($1::uuid,ST_SetSRID(ST_MakePoint(130.5,20.5),4326)::geography,NOW()-INTERVAL '31 minutes')`, owner)
	if w := call("POST", "/driver/availability", `{"available":true}`, 409); !strings.Contains(w.Body.String(), "location_stale") {
		t.Fatal(w.Body.String())
	}
	exec(`UPDATE driver_live_locations SET recorded_at=NOW() WHERE driver_id=$1::uuid`, owner)
	exec(`UPDATE driver_live_locations SET location=ST_SetSRID(ST_MakePoint(132.5,20.5),4326)::geography WHERE driver_id=$1::uuid`, owner)
	if w := call("POST", "/driver/availability", `{"available":true}`, 409); !strings.Contains(w.Body.String(), "market_unavailable") {
		t.Fatal(w.Body.String())
	}
	exec(`UPDATE driver_live_locations SET location=ST_SetSRID(ST_MakePoint(130.5,20.5),4326)::geography WHERE driver_id=$1::uuid`, owner)
	exec(`INSERT INTO driver_operating_accounts(driver_id,balance_kobo) VALUES($1::uuid,-1)`, owner)
	if w := call("POST", "/driver/availability", `{"available":true}`, 409); !strings.Contains(w.Body.String(), "operating_balance_low") {
		t.Fatal(w.Body.String())
	}
	exec(`UPDATE driver_operating_accounts SET balance_kobo=0 WHERE driver_id=$1::uuid`, owner)
	call("POST", "/driver/availability", `{"available":true}`, 200)
	var available bool
	var slug, plate string
	if err = pool.QueryRow(ctx, `SELECT available,package_slug,car_plate FROM drivers WHERE id=$1::uuid`, owner).Scan(&available, &slug, &plate); err != nil || !available || slug != "" || plate != "" {
		t.Fatalf("registered courier invented passenger vehicle: %v %q %q %v", available, slug, plate, err)
	}
	dash := call("GET", "/driver/dashboard", "", 200)
	var envelope struct {
		Data struct {
			EligibleToDrive    bool `json:"eligibleToDrive"`
			EligibleToGoOnline bool `json:"eligibleToGoOnline"`
			Availability       struct {
				Available bool `json:"available"`
			} `json:"availability"`
		} `json:"data"`
	}
	if json.Unmarshal(dash.Body.Bytes(), &envelope) != nil || envelope.Data.EligibleToDrive || !envelope.Data.EligibleToGoOnline || !envelope.Data.Availability.Available {
		t.Fatalf("dashboard denied courier: %s", dash.Body.String())
	}
	if _, err = repository.UpsertOnline(ctx, &driverpb.Driver{Id: owner, PackageSlug: "sedan"}); err == nil {
		t.Fatal("courier spoofed a passenger category")
	}
	// Actual matching and decline preserve delivery-only availability.
	fare, trip := uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::uuid,$2::uuid,'sedan',650000,'{}')`, fare, rider)
	exec(`INSERT INTO trips(id,rider_id,ride_fare_id,status,market_code) VALUES($1::uuid,$2::uuid,$3::uuid,'pending',$4)`, trip, rider, fare, market)
	exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams) VALUES($1::uuid,'small',5000)`, trip)
	payload := []byte(fmt.Sprintf(`{"trip":{"id":%q,"riderID":%q,"status":"pending","selectedFare":{"packageSlug":"sedan"}}}`, trip, rider))
	if _, err = repository.MatchAndReserve(ctx, trip, "sedan", 20.5, 130.5, 15000, 20*time.Second, payload); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.DeclineAssignment(ctx, trip, owner); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT available FROM drivers WHERE id=$1::uuid`, owner).Scan(&available); err != nil || !available {
		t.Fatalf("decline forced courier offline: %v %v", available, err)
	}
	// Timeout and pre-pickup cancellation also retain the delivery lane.
	newJob := func() (string, []byte) {
		t.Helper()
		fareID, jobID := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::uuid,$2::uuid,'sedan',650000,'{}')`, fareID, rider)
		exec(`INSERT INTO trips(id,rider_id,ride_fare_id,status,market_code) VALUES($1::uuid,$2::uuid,$3::uuid,'pending',$4)`, jobID, rider, fareID, market)
		exec(`INSERT INTO logistics_trip_requirements(trip_id,size,weight_grams) VALUES($1::uuid,'small',5000)`, jobID)
		return jobID, []byte(fmt.Sprintf(`{"trip":{"id":%q,"riderID":%q,"status":"pending","selectedFare":{"packageSlug":"sedan"}}}`, jobID, rider))
	}
	expiredTrip, expiredPayload := newJob()
	if _, err = repository.MatchAndReserve(ctx, expiredTrip, "sedan", 20.5, 130.5, 15000, 20*time.Second, expiredPayload); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.UpsertOnline(ctx, &driverpb.Driver{Id: owner}); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT available FROM drivers WHERE id=$1::uuid`, owner).Scan(&available); err != nil || available {
		t.Fatal("re-register freed a pending offer", err)
	}
	exec(`UPDATE driver_assignments SET expires_at=NOW()-INTERVAL '1 second' WHERE trip_id=$1::uuid`, expiredTrip)
	if _, err = repository.ExpireOffers(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT available FROM drivers WHERE id=$1::uuid`, owner).Scan(&available); err != nil || !available {
		t.Fatal("offer timeout forced courier offline", err)
	}
	cancelledTrip, cancelledPayload := newJob()
	if _, err = repository.MatchAndReserve(ctx, cancelledTrip, "sedan", 20.5, 130.5, 15000, 20*time.Second, cancelledPayload); err != nil {
		t.Fatal(err)
	}
	trips := triprepo.NewPostgresRepository(pool)
	if _, err = trips.UpdateWithDriver(ctx, cancelledTrip, &trippb.TripDriver{Id: owner}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.UpsertOnline(ctx, &driverpb.Driver{Id: owner}); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT available FROM drivers WHERE id=$1::uuid`, owner).Scan(&available); err != nil || available {
		t.Fatal("re-register freed an accepted job", err)
	}
	if _, _, err = trips.Cancel(ctx, cancelledTrip, owner, "Legacy bypass"); err == nil {
		t.Fatal("delivery cancelled through passenger API")
	}
	if err = pool.QueryRow(ctx, `SELECT available FROM drivers WHERE id=$1::uuid`, owner).Scan(&available); err != nil || available {
		t.Fatal("rejected legacy cancellation released custody", err)
	}
	// A changed declaration invalidates online approval on the next GPS refresh.
	// Staff send the application back for review: the partner drops offline.
	exec(`UPDATE driver_profiles SET admin_status='pending' WHERE driver_id=$1::uuid`, owner)
	if _, err = repository.UpdateLocation(ctx, owner, 20.5, 130.5); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT available FROM drivers WHERE id=$1::uuid`, owner).Scan(&available); err != nil || available {
		t.Fatalf("stale approval stayed available: %v %v", available, err)
	}
	call("POST", "/driver/availability", `{"available":true}`, 403)
	call("POST", "/driver/availability", `{"available":false}`, 200)
	// The owning service also checks socket presence for direct registration.
	exec(`UPDATE driver_profiles SET admin_status='approved',updated_at=NOW(),admin_reviewed_at=NOW() WHERE driver_id=$1::uuid`, owner)
	exec(`DELETE FROM driver_socket_sessions WHERE driver_id=$1::uuid`, owner)
	if _, err = repository.UpsertOnline(ctx, &driverpb.Driver{Id: owner}); err == nil {
		t.Fatal("direct registration bypassed socket requirement")
	}

}
