package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// Real phone OTP/session contracts with an in-memory sender; no SMS is sent.
func TestInterstatePhoneHandoffAcrossSessions(t *testing.T) {
	dsn := os.Getenv("INTERSTATE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("disposable interstate database required")
	}
	ctx := context.Background()
	pool, err := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = shareddb.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	driver, trip := uuid.NewString(), uuid.NewString()
	seedInterstateDriver(t, ctx, pool, driver, "Tunde", 4)
	code := strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "")[:8])
	if _, err = pool.Exec(ctx, `INSERT INTO scheduled_ride_policies(enabled,interstate_enabled) VALUES(false,true)`); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO interstate_trips(id,driver_id,vehicle_id,from_city,to_city,from_point,to_point,depart_at,seats,price_naira,share_code)
 SELECT $1::uuid,$2::uuid,id,'Lagos','Enugu','Ojota gate','Holy Ghost junction',NOW()+INTERVAL '2 days',4,25000,$3 FROM driver_vehicle_records WHERE driver_id=$2::uuid`, trip, driver, code); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	users := gatewayauth.NewPostgresUserStore(pool)
	sender := &recordingEmailOTPSender{}
	registerPhoneAuthRoutes(router, pool, users, PhoneAuthConfig{OTPPepper: []byte("01234567890123456789012345678901"), Sender: sender})
	group := router.Group("", gatewayauth.NewSessionMiddleware(pool, users).Authenticate)
	registerPhoneSessionRoutes(group, pool)
	group.POST("/auth/register", func(c *gin.Context) { registerRoleHandler(c, users) })
	(&interstateAPI{pool: pool}).register(group)
	call := func(method, path, token string, body any, status int) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s status %d want %d: %s", method, path, w.Code, status, w.Body)
		}
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if data, ok := result["data"].(map[string]any); ok {
			return data
		}
		return result
	}
	phone := fmt.Sprintf("+23480%08d", uint64(time.Now().UnixNano())%100000000)
	login := func() map[string]any {
		t.Helper()
		c := call("POST", "/auth/phone/otp/request", "", gin.H{"phone": phone}, 202)
		dest, otp := sender.sent()
		if dest != phone {
			t.Fatal("OTP sent to wrong phone")
		}
		return call("POST", "/auth/phone/otp/verify", "", gin.H{"phone": phone, "challengeId": c["challengeId"], "code": otp, "deviceName": "Interstate handoff test"}, 200)
	}
	call("POST", "/t/"+code, "", gin.H{"seats": 2}, 401)
	browser := login()
	browserToken := browser["accessToken"].(string)
	saved := call("POST", "/t/"+code, browserToken, gin.H{"seats": 2}, 200)
	userID := browser["user"].(map[string]any)["id"].(string)
	var roles []string
	var bookings int
	if err = pool.QueryRow(ctx, `SELECT roles FROM users WHERE id=$1::uuid`, userID).Scan(&roles); err != nil || len(roles) != 0 {
		t.Fatal("saving enrolled the visitor")
	}
	if err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM interstate_bookings WHERE trip_id=$1::uuid`, trip).Scan(&bookings); err != nil || bookings != 0 {
		t.Fatal("saving booked a seat")
	}
	call("POST", "/auth/logout", browserToken, nil, 200)
	call("POST", "/t/"+code, browserToken, gin.H{"seats": 3}, 401)
	// Simulate the time spent installing, then sign in from a fresh session.
	if _, err = pool.Exec(ctx, `UPDATE auth_otp_challenges SET created_at=created_at-INTERVAL '2 minutes' WHERE destination=$1`, phone); err != nil {
		t.Fatal(err)
	}
	app := login()
	appToken := app["accessToken"].(string)
	call("GET", "/rider/interstate/link-intent", appToken, nil, 403)
	call("POST", "/auth/register", appToken, gin.H{"role": "rider"}, 200)
	recovered := call("GET", "/rider/interstate/link-intent", appToken, nil, 200)["intent"].(map[string]any)
	if recovered["id"] != saved["id"] || recovered["code"] != code || recovered["seats"] != float64(2) {
		t.Fatal("fresh app session lost the selection")
	}
	call("GET", "/rider/interstate/shared/"+code, appToken, nil, 200)
	call("DELETE", "/rider/interstate/link-intent/"+saved["id"].(string), appToken, nil, 200)
	if call("GET", "/rider/interstate/link-intent", appToken, nil, 200)["intent"] != nil {
		t.Fatal("selection reappeared after acknowledgement")
	}
}
