package handler

import (
	"context"
	"errors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	gatewayauth "github.com/luxipha/heyGo_backend/services/api-gateway/auth"
	sharedauth "github.com/luxipha/heyGo_backend/shared/auth"
	shareddb "github.com/luxipha/heyGo_backend/shared/db"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type deliveryHTTPVerifier struct{}

func (deliveryHTTPVerifier) Verify(ctx context.Context, token string) (sharedauth.Identity, error) {
	if token != "test" {
		return sharedauth.Identity{}, errors.New("test authentication required")
	}
	return contractTestVerifier{}.Verify(ctx, token)
}

type deliveryHTTPUsers struct {
	id    string
	roles []string
}

func (s deliveryHTTPUsers) UpsertIdentity(context.Context, sharedauth.Identity) (gatewayauth.User, error) {
	return gatewayauth.User{ID: s.id, Roles: s.roles}, nil
}
func (s deliveryHTTPUsers) AddRole(context.Context, string, string) (gatewayauth.User, error) {
	return gatewayauth.User{}, nil
}
func TestDeliveryRegisteredHTTPAuthorizationAndFinancePolicy(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	pool, e := shareddb.NewPostgresPool(ctx, shareddb.Config{URL: dsn, MaxConns: 4})
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	if e = shareddb.Migrate(ctx, pool); e != nil {
		t.Fatal(e)
	}
	owner, staff := uuid.NewString(), uuid.NewString()
	if _, e = pool.Exec(ctx, `INSERT INTO users(id,roles)VALUES($1::uuid,ARRAY['rider','driver'])`, owner); e != nil {
		t.Fatal(e)
	}
	if _, e = pool.Exec(ctx, `INSERT INTO admin_users(id,username,password_hash,role)VALUES($1::uuid,$1,'test','finance')`, staff); e != nil {
		t.Fatal(e)
	}
	token := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	if _, e = pool.Exec(ctx, `INSERT INTO admin_sessions(token_hash,admin_id,expires_at)VALUES($1,$2::uuid,$3)`, adminTokenHash(token), staff, time.Now().Add(time.Hour)); e != nil {
		t.Fatal(e)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	auth := gatewayauth.NewMiddleware(deliveryHTTPVerifier{}, deliveryHTTPUsers{owner, []string{"rider", "driver"}})
	registerDeliveryRoutes(router, router.Group("/", auth.Authenticate), pool, nil, PhoneAuthConfig{ResendSecretKey: []byte("01234567890123456789012345678901")})
	registerAdminRoutes(router, pool, nil)
	call := func(method, path, body string, authUser, admin, csrf bool, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if authUser {
			r.Header.Set("Authorization", "Bearer test")
		}
		if admin {
			r.AddCookie(&http.Cookie{Name: adminCookieName, Value: token})
		}
		if csrf {
			r.Header.Set("X-CSRF-Token", adminCSRF(token))
		}
		router.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
	}
	call("GET", "/recipient/deliveries", "", false, false, false, 401)
	call("GET", "/recipient/deliveries", "", true, false, false, 200)
	call("GET", "/recipient/deliveries/"+uuid.NewString(), "", true, false, false, 404)
	call("POST", "/recipient/deliveries/"+uuid.NewString()+"/rating", `{"rating":4}`, false, false, false, 401)
	call("POST", "/recipient/deliveries/"+uuid.NewString()+"/rating", `{"rating":4}`, true, false, false, 404)
	call("GET", "/rider/deliveries", "", false, false, false, 401)
	call("GET", "/rider/deliveries", "", true, false, false, 200)
	call("GET", "/driver/deliveries", "", true, false, false, 200)
	call("GET", "/driver/deliveries/routes", "", true, false, false, 200)
	call("GET", "/driver/deliveries/scheduled?routeId=bad", "", true, false, false, 400)
	call("POST", "/rider/deliveries/quotes", `{"unknown":true}`, true, false, false, 400)
	call("GET", "/rider/deliveries/"+uuid.NewString(), "", true, false, false, 404)
	call("GET", "/delivery-tracking", "", false, false, false, 404)
	policy := `{"marketCode":"HTTP_DELIVERY_` + uuid.NewString() + `","service":"express","size":"small","enabled":false,"baseKobo":100000,"perKmKobo":10000,"maxWeightGrams":10000,"maxDistanceMeters":50000,"minimumAdvanceHours":72,"commissionBps":0,"returnEarningBps":2500,"paymentMethods":["cash_on_delivery"],"reason":"Synthetic finance policy"}`
	call("GET", "/admin/pricing/logistics", "", false, false, false, 401)
	call("PUT", "/admin/pricing/logistics", policy, false, true, false, 403)
	call("PUT", "/admin/pricing/logistics", policy, false, true, true, 200)
	call("PUT", "/admin/pricing/logistics", policy, false, true, true, 409)
	call("GET", "/admin/pricing/logistics", "", false, true, false, 200)
	commissionBody := `{"service":"logistics.express","marketCode":"COMMISSION_HTTP_` + uuid.NewString() + `","enabled":true,"commissionBps":1500,"cancellationBeforePickupBps":0,"returnFareBps":2500,"reason":"Synthetic commission policy"}`
	call("GET", "/admin/pricing/commissions", "", false, false, false, 401)
	call("PUT", "/admin/pricing/commissions", commissionBody, false, true, false, 403)
	call("PUT", "/admin/pricing/commissions", commissionBody, false, true, true, 200)
	call("PUT", "/admin/pricing/commissions", commissionBody, false, true, true, 409)
	call("GET", "/admin/pricing/commissions", "", false, true, false, 200)
	call("GET", "/admin/deliveries", "", false, true, false, 200)
	call("GET", "/admin/deliveries/"+uuid.NewString(), "", false, true, false, 404)
	call("PUT", "/admin/settings/logistics-sms", `{"templateCode":"test"}`, false, true, true, 403)
	for _, entry := range []struct{ method, path, want string }{{"POST", "/admin/deliveries/:deliveryID/refunds", permissionFinanceWrite}, {"GET", "/admin/deliveries/:deliveryID", permissionTripRead}, {"POST", "/admin/deliveries/:deliveryID/issues/:issueID/resolve", permissionSupportWrite}, {"PUT", "/admin/settings/logistics-sms", permissionSettings}} {
		if got := adminRoutePermission(entry.method, entry.path); got != entry.want {
			t.Fatalf("permission %s != %s", got, entry.want)
		}
	}
}
