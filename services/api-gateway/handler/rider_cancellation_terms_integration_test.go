package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
)

func TestRiderCancellationTermsFollowNoShowPolicy(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: url, MaxConns: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	rider, other, driver, admin1, admin2, policy := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	market := "TERMS_" + strings.ToUpper(policy[:8])
	for _, u := range []struct{ id, role string }{{rider, "rider"}, {other, "rider"}, {driver, "driver"}} {
		if _, err = pool.Exec(ctx, `INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::UUID,$2,$3,ARRAY[$4])`, u.id, "terms:"+u.id, "terms:"+u.id, u.role); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{admin1, admin2} {
		if _, err = pool.Exec(ctx, `INSERT INTO admin_users(id,username,password_hash) VALUES($1::UUID,$2,'test')`, id, "terms-"+id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(ctx, `INSERT INTO drivers(id,name,car_plate,package_slug,status,online_requested,online_market_code) VALUES($1::UUID,'Driver','TEST','sedan','offline',FALSE,$2)`, driver, market); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO no_show_policies(id,market_code,version,wait_minutes,fee_kobo,status,effective_from,created_by,approved_by,approved_at)
		VALUES($1::UUID,$2,1,5,50000,'approved',NOW()-INTERVAL '1 day',$3::UUID,$4::UUID,NOW()-INTERVAL '1 day')`, policy, market, admin1, admin2); err != nil {
		t.Fatal(err)
	}
	api := &riderTripAPI{pool: pool}
	trip := func(status string, arrivedMinutes *int) string {
		tripID, fareID := uuid.NewString(), uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO ride_fares(id,rider_id,package_slug,total_fare_minor,route) VALUES($1::UUID,$2::UUID,'sedan',10000,'{}'::JSONB)`, fareID, rider); err != nil {
			t.Fatal(err)
		}
		var arrived any
		if arrivedMinutes != nil {
			arrived = time.Now().Add(-time.Duration(*arrivedMinutes) * time.Minute)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO trips(id,rider_id,ride_fare_id,assigned_driver_id,status,market_code,arrived_at) VALUES($1::UUID,$2::UUID,$3::UUID,$4::UUID,$5,$6,$7)`, tripID, rider, fareID, driver, status, market, arrived); err != nil {
			t.Fatal(err)
		}
		return tripID
	}
	terms := func(tripID, user string) (int, map[string]any) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/rider/trips/"+tripID+"/cancellation", nil)
		c.Params = gin.Params{{Key: "tripID", Value: tripID}}
		c.Set("authenticated-user", gatewayauth.User{ID: user, Roles: []string{"rider"}})
		api.cancellationTerms(c)
		var body struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body.Data
	}
	three, ten := 3, 10
	for _, tc := range []struct {
		name, status string
		arrived      *int
		free         bool
		fee          float64
		reason       string
	}{
		{"before_arrival", "accepted", nil, true, 0, "driver_not_arrived"},
		{"inside_wait", "arrived", &three, true, 0, "within_wait_period"},
		{"after_wait", "arrived", &ten, false, 50000, "wait_period_elapsed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, data := terms(trip(tc.status, tc.arrived), rider)
			if code != http.StatusOK || data["free"] != tc.free || data["feeKobo"] != tc.fee || data["reason"] != tc.reason || data["cancellable"] != true {
				t.Fatalf("status=%d terms=%v", code, data)
			}
		})
	}
	if code, data := terms(trip("started", &ten), rider); code != http.StatusOK || data["cancellable"] != false {
		t.Fatalf("started trip: status=%d terms=%v", code, data)
	}
	if code, _ := terms(trip("arrived", &ten), other); code != http.StatusNotFound {
		t.Fatalf("another rider's trip: status=%d", code)
	}
}
