package handler

import (
	"context"
	"github.com/gin-gonic/gin"
	"github.com/luxipha/heyGo_backend/shared/delivery"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeDeliveryTracker struct{ err error }

func (f fakeDeliveryTracker) Track(context.Context, string) (map[string]any, error) {
	return map[string]any{"stage": "collected", "id": "private-trip-id", "pickupCode": "secret-custody-code", "phone": "private-phone"}, f.err
}
func TestPublicTrackingPageIsMinimalAndPrivate(t *testing.T) {
	for _, missing := range []bool{false, true} {
		router := gin.New()
		tracker := fakeDeliveryTracker{}
		if missing {
			tracker.err = &delivery.Problem{Status: 404, Code: "tracking_not_found"}
		}
		registerDeliveryTrackingWeb(router, tracker)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/t/AbCd1234efGh", nil))
		want := 200
		if missing {
			want = 404
		}
		if w.Code != want {
			t.Fatalf("status %d", w.Code)
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatal("missing privacy headers")
		}
		body := w.Body.String()
		if !missing && (!strings.Contains(body, "Verify your phone") || !strings.Contains(body, "/delivery-web/assets/app.js") || !strings.Contains(body, "completed-view")) {
			t.Fatal("missing standalone recipient web journey")
		}
		if strings.Contains(body, "heygo://") {
			t.Fatal("web journey redirected to app")
		}
		if !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self'") {
			t.Fatal("missing script policy")
		}
		if !missing && !strings.Contains(body, "Package collected") {
			t.Fatal("missing status")
		}
		for _, private := range []string{"private-trip-id", "secret-custody-code", "private-phone"} {
			if strings.Contains(body, private) {
				t.Fatal("private delivery data rendered")
			}
		}
	}
}

func TestTrackingRoutesShareAnIPBudget(t *testing.T) {
	router := gin.New()
	registerDeliveryTrackingWeb(router, fakeDeliveryTracker{err: &delivery.Problem{Status: 404, Code: "tracking_not_found"}})
	for i := 0; i < 12; i++ {
		path := "/t/WRONGWRONGWRONG"
		if i%2 == 1 {
			path = "/delivery-tracking"
		}
		request := httptest.NewRequest("GET", path, nil)
		request.RemoteAddr = "192.0.2.10:1234"
		request.Header.Set("Authorization", "Bearer WRONGWRONGWRONG")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, request)
		want := 404
		if i >= 10 {
			want = 429
		}
		if w.Code != want {
			t.Fatalf("attempt %d got %d want %d", i+1, w.Code, want)
		}
		if i >= 10 && (w.Header().Get("Retry-After") == "" || w.Header().Get("Cache-Control") != "no-store") {
			t.Fatal("missing retry or cache header")
		}
	}
	request := httptest.NewRequest("GET", "/t/WRONGWRONGWRONG", nil)
	request.RemoteAddr = "192.0.2.11:1234"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, request)
	if w.Code != 404 {
		t.Fatal("unrelated IP consumed another IP's budget")
	}
}

func TestDeliveryWebAssetsAndCodePrivacy(t *testing.T) {
	r := gin.New()
	registerDeliveryTrackingWeb(r, fakeDeliveryTracker{})
	for _, name := range []string{"app.js", "style.css", "map.mjs", "fonts/Outfit-Bold.ttf"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/delivery-web/assets/"+name, nil))
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Fatalf("missing %s: %d", name, w.Code)
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/delivery-web/assets/page.html", nil))
	if w.Code != 404 {
		t.Fatal("raw template exposed")
	}
	js, _ := deliveryWebFiles.ReadFile("delivery_web/app.js")
	for _, unsafe := range []string{"localStorage", "sessionStorage", "innerHTML"} {
		// The explanatory comment can mention storage; executable access may not.
		if strings.Contains(string(js), unsafe+".") {
			t.Fatalf("unsafe browser primitive %s", unsafe)
		}
	}
}

func TestDeliveryWebOTPIsScopedBeforeSending(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		requests := 0
		r := gin.New()
		check := func(_ context.Context, token, phone string) error {
			if token != "ABCDEFGHKMNP2345" || phone != "+2348012345678" {
				t.Fatal("unscoped verification")
			}
			if !allowed {
				return &delivery.Problem{Status: 403, Code: "tracking_recipient_mismatch"}
			}
			return nil
		}
		r.POST("/t/:trackingCode/otp", deliveryWebOTPHandler(check, func(c *gin.Context) {
			requests++
			var body struct {
				Phone string `json:"phone"`
			}
			if c.ShouldBindJSON(&body) != nil || body.Phone != "+2348012345678" {
				t.Fatal("OTP handler did not receive normalized phone")
			}
			c.JSON(202, gin.H{"data": gin.H{"challengeId": "challenge"}})
		}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/t/ABCDEFGHKMNP2345/otp", strings.NewReader(`{"phone":"0801 234 5678"}`)))
		if allowed && (w.Code != 202 || requests != 1) {
			t.Fatal("valid recipient blocked")
		}
		if !allowed && (w.Code != 403 || requests != 0) {
			t.Fatal("OTP sent to unrelated phone")
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("verification response cacheable")
		}
	}
}
