package handler

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"github.com/luxipha/heyGo_backend/shared/logistics"
)

func TestLogisticsProfilesOwnershipValidationAndConcurrentSave(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL required")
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
	owner, other := uuid.NewString(), uuid.NewString()
	for _, id := range []string{owner, other} {
		if _, err = pool.Exec(ctx, `INSERT INTO users(id,casper_id_user_id,human_id,roles) VALUES($1::uuid,$1,$1,ARRAY['driver'])`, id); err != nil {
			t.Fatal(err)
		}
	}
	defer pool.Exec(ctx, `DELETE FROM users WHERE id=ANY($1::uuid[])`, []string{owner, other})
	gin.SetMode(gin.TestMode)
	call := func(who, method, body string) *httptest.ResponseRecorder {
		r := gin.New()
		auth := gatewayauth.NewMiddleware(contractTestVerifier{}, safetyContactTestUsers{id: who})
		registerDriverRoutes(r.Group("/", auth.Authenticate), pool, nil)
		req := httptest.NewRequest(method, "/driver/logistics-profile", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	check := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("got %d want %d: %s", w.Code, status, w.Body.String())
		}
	}
	body := `{"wheelType":"bicycle","purpose":"packages","carrier":"backpack","maxWeightGrams":5000,"packageSlots":1,"sizes":["small"],"withPassengers":false,"version":0}`
	for _, bad := range []string{strings.Replace(body, "packages", "rides", 1), strings.Replace(body, "small", "large", 1), strings.TrimSuffix(body, "}") + `,"dispatchEnabled":true}`, body + body} {
		check(call(owner, "PUT", bad), 400)
	}
	check(call(owner, "PUT", body), 200)
	check(call(owner, "PUT", body), 409)
	get := call(owner, "GET", "")
	check(get, 200)
	var envelope struct {
		Data struct {
			Profile         *logistics.Profile `json:"profile"`
			DispatchEnabled bool               `json:"dispatchEnabled"`
		} `json:"data"`
	}
	if err = json.Unmarshal(get.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Data.Profile == nil || envelope.Data.Profile.Version != 1 || envelope.Data.DispatchEnabled {
		t.Fatalf("unexpected read %s", get.Body.String())
	}
	isolated := call(other, "GET", "")
	check(isolated, 200)
	if !strings.Contains(isolated.Body.String(), `"profile":null`) {
		t.Fatalf("other account saw profile: %s", isolated.Body.String())
	}
	// Both writers read revision one. Exactly one may commit revision two.
	updated := strings.Replace(body, `"version":0`, `"version":1`, 1)
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); codes <- call(owner, "PUT", updated).Code }()
	}
	wg.Wait()
	close(codes)
	successes, conflicts := 0, 0
	for c := range codes {
		if c == 200 {
			successes++
		}
		if c == 409 {
			conflicts++
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent saves: success=%d conflict=%d", successes, conflicts)
	}
	// Saving logistics choices never creates online-driver state or approvals.
	var count int
	if err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM drivers WHERE id=$1::uuid`, owner).Scan(&count); err != nil || count != 0 {
		t.Fatalf("declaration enrolled driver: %d %v", count, err)
	}
}
